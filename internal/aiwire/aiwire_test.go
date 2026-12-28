package aiwire

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/problem"
)

// client returns an in-memory client on h.
func client(t *testing.T, h http.HandlerFunc) *httpclient.Client {
	t.Helper()
	c, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, h)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })

	return c
}

// call returns a Call on c with a gate of n places.
func call(c *httpclient.Client, n int) Call {
	return Call{Client: c, Gate: NewGate(n), Provider: "p", URL: "https://api.test/v1", Header: http.Header{"X-Api-Key": {"sk-secret"}}, Body: map[string]int{"a": 1},
		Idle: time.Minute, MaxEvent: 1 << 10, MaxStream: 1 << 20}
}

// collect reads every event and the error that ended them.
func collect(ctx context.Context, c Call) ([]string, error) {
	var got []string
	for e, err := range Events(ctx, c) {
		if err != nil {
			return got, err
		}

		got = append(got, e.Name+":"+e.Data)
	}

	return got, nil
}

func TestEvents(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Accept") != "text/event-stream" || r.Header.Get("X-Api-Key") != "sk-secret" || string(b) != `{"a":1}` {
			w.WriteHeader(400)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: a\ndata: 1\n\nevent: b\ndata: 2\n\n")
	})

	got, err := collect(t.Context(), call(c, 1))
	if err != nil || fmt.Sprint(got) != "[a:1 b:2]" {
		t.Fatalf("events = %v, %v", got, err)
	}

	// Breaking out frees the gate's place.
	cl := call(c, 1)
	for range Events(t.Context(), cl) {
		break
	}

	if len(cl.Gate) != 0 {
		t.Fatal("place not freed")
	}
}

// TestIdle checks that only events Progress accepts keep a call open:
// pings every 59s end it at 60s; a progress event restarts the clock.
func TestIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ended := make(chan struct{})
		c := client(t, func(w http.ResponseWriter, r *http.Request) {
			defer close(ended)
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: delta\ndata: x\n\n")
			w.(http.Flusher).Flush()
			for {
				select {
				case <-time.After(59 * time.Second):
					io.WriteString(w, "event: ping\ndata: {}\n\n")
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
			}
		})

		cl := call(c, 1)
		cl.Progress = func(e httpclient.Event) bool { return e.Name != "ping" }
		start := time.Now()
		got, err := collect(t.Context(), cl)
		if !errors.Is(err, httpclient.ErrIdle) || len(got) != 2 || time.Since(start) != time.Minute {
			t.Fatalf("idle = %v, %v after %v", got, err, time.Since(start))
		}

		<-ended
	})
}

func TestBusy(t *testing.T) {
	cl := call(nil, 1)
	cl.Gate <- struct{}{}
	if _, err := collect(t.Context(), cl); !errors.Is(err, ai.ErrBusy) || !errors.Is(err, problem.Unavailable) {
		t.Fatalf("events = %v", err)
	}

	if _, err := JSON[int](t.Context(), cl); !errors.Is(err, ai.ErrBusy) {
		t.Fatalf("json = %v", err)
	}
}

// TestRefused checks a provider's refusal: its kind, its Retry-After, its
// body with the key removed, and which statuses are sent again.
func TestRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n atomic.Int32
		c := client(t, func(w http.ResponseWriter, r *http.Request) {
			status := map[string]int{"/429": 429, "/500": 500, "/402": 402}[r.URL.Path]
			n.Add(1)
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(status)
			io.WriteString(w, `{"error":"bad key sk-secret","auth":"Bearer tok"}`)
		})

		cl := call(c, 1)
		cl.Header.Set("Authorization", "Bearer tok")
		cl.URL = "https://api.test/429"
		_, err := collect(t.Context(), cl)
		pe, ok := errors.AsType[*ai.ProviderError](err)
		if !ok || pe.Kind != "rate_limited" || pe.Status != 429 || pe.RetryAfter != 7*time.Second || strings.Contains(string(pe.Body()), "sk-secret") || strings.Contains(string(pe.Body()), "tok") || pe.Provider != "p" {
			t.Fatalf("429 = %#v, body %s", err, pe.Body())
		}

		// A 429 is retried (default 2 more attempts); a 500 is not.
		if n.Load() != 3 {
			t.Fatalf("429 sent %d times", n.Load())
		}

		n.Store(0)
		cl.URL = "https://api.test/500"
		if _, err := JSON[int](t.Context(), cl); err == nil || n.Load() != 1 {
			t.Fatalf("500 = %v, sent %d times", err, n.Load())
		}
	})
}

func TestKindOf(t *testing.T) {
	for status, want := range map[int]string{429: "rate_limited", 503: "overloaded", 529: "overloaded", 402: "credits", 401: "auth", 403: "auth", 400: "invalid", 404: "invalid", 500: "failed", 504: "failed"} {
		if got := kindOf(status); got != want {
			t.Errorf("KindOf(%d) = %q, want %q", status, got, want)
		}
	}
}

func TestJSON(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			io.WriteString(w, `{`)
			return
		}

		io.WriteString(w, `{"n":3}`)
	})

	cl := call(c, 1)
	got, err := JSON[struct {
		N int `json:"n"`
	}](t.Context(), cl)
	if err != nil || got.N != 3 {
		t.Fatalf("json = %+v, %v", got, err)
	}

	cl.URL = "https://api.test/bad"
	if _, err := JSON[struct {
		N int `json:"n"`
	}](t.Context(), cl); err == nil {
		t.Fatal("decoded a bad body")
	}

	// A body that will not encode, and a URL that will not parse.
	cl.Body = make(chan int)
	if _, err := collect(t.Context(), cl); err == nil {
		t.Fatal("sent a body that cannot encode")
	}

	cl.Body, cl.URL = nil, "://"
	if _, err := JSON[int](t.Context(), cl); err == nil {
		t.Fatal("sent to a bad URL")
	}

	// A call whose context is done fails in the client.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cl.URL = "https://api.test/v1"
	if _, err := collect(ctx, cl); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled = %v", err)
	}
}

// TestCut checks a call that fails on the wire after a 200.
func TestCut(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: a\n\ndata: cut")
	})

	got, err := collect(t.Context(), call(c, 1))
	if !errors.Is(err, io.ErrUnexpectedEOF) || len(got) != 1 {
		t.Fatalf("cut = %v, %v", got, err)
	}
}

// TestRetryAfter checks that a provider's Retry-After is kept within 0 to
// an hour, so a huge one cannot overflow.
func TestRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var after atomic.Value
		c := client(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", after.Load().(string))
			w.WriteHeader(402)
		})

		for in, want := range map[string]time.Duration{"7": 7 * time.Second, "-5": 0, "100000": time.Hour, "9223372036854775807": time.Hour} {
			after.Store(in)
			_, err := collect(t.Context(), call(c, 1))
			if pe, ok := errors.AsType[*ai.ProviderError](err); !ok || pe.RetryAfter != want {
				t.Errorf("Retry-After %s = %v, want %v", in, err, want)
			}
		}
	})
}

// TestRedactAtCut checks that a key across the 64 KiB cut is removed whole,
// not left in part.
func TestRedactAtCut(t *testing.T) {
	h := http.Header{"Authorization": {"Bearer sk-secret-key"}}
	body := []byte(strings.Repeat("x", maxErrorBody-8) + "sk-secret-key and more")
	if got := Redact(body, h); len(got) > maxErrorBody || strings.Contains(string(got), "sk-secre") {
		t.Errorf("Redact left %q at the cut", got[max(0, len(got)-16):])
	}
}

// TestCheckURL checks which provider URLs a key may cross.
func TestCheckURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"": true, "https://api.example.com/v1": true, "http://localhost:8080": true, "http://127.0.0.1:9/": true, "http://[::1]:9": true,
		"http://api.example.com": false, "http://10.0.0.5": false, "ftp://localhost": false, "api.example.com": false, "https:": false, "https:///v1": false,
	} {
		if err := CheckURL(raw); (err == nil) != ok {
			t.Errorf("CheckURL(%q) = %v, want ok %v", raw, err, ok)
		}
	}

	err := CheckURL("http://user:hunter2@api.example.com/path?key=hunter2")
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "http://api.example.com must be https") {
		t.Errorf("CheckURL with a password = %v", err)
	}

	if err := CheckURL("://"); err == nil || err.Error() != "ai: AIURL is not a URL" {
		t.Errorf("CheckURL(://) = %v", err)
	}
}

// TestRedactReadAtCut checks that an error body with a key across the
// 64 KiB cut has the key removed whole: the read goes past the cut, so
// Redact sees all of it.
func TestRedactReadAtCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := client(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(402)
			io.WriteString(w, strings.Repeat("x", maxErrorBody-8)+"sk-secret-key and more")
		})

		cl := call(c, 1)
		cl.Header.Set("Authorization", "Bearer sk-secret-key")
		_, err := collect(t.Context(), cl)
		pe, ok := errors.AsType[*ai.ProviderError](err)
		if !ok || len(pe.Body()) > maxErrorBody || strings.Contains(string(pe.Body()), "sk-secre") {
			t.Fatalf("body ends %q, want no part of the key", pe.Body()[max(0, len(pe.Body())-16):])
		}
	})
}

// TestRedactEncoded checks that a key echoed URL-encoded or JSON-escaped,
// whole or in part, in either case of hex, is removed too.
func TestRedactEncoded(t *testing.T) {
	h := http.Header{"X-Api-Key": {"sk-ab"}}
	for in, want := range map[string]string{
		`raw sk-ab end`:                           `raw [redacted] end`,
		`url sk%2Dab and %73%6B%2d%61%62 end`:     `url [redacted] and [redacted] end`,
		`json \u0073\u006b-ab and sk\u002Dab end`: `json [redacted] and [redacted] end`,
		`near sk-a and sk%2 and \u00 end`:         `near sk-a and sk%2 and \u00 end`,
	} {
		if got := string(Redact([]byte(in), h)); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}

	// A key with / % or \ is found in each form JSON or a URL gives it.
	odd := http.Header{"X-Api-Key": {`ab/c%d\e`}}
	for _, in := range []string{`ab/c%d\e`, `ab\/c%d\\e`, `ab%2Fc%25d%5Ce`, `ab\u002fc\u0025d\u005ce`, `ab/c%25d\e`} {
		if got := string(Redact([]byte("x "+in+" y"), odd)); got != "x [redacted] y" {
			t.Errorf("Redact(%q) = %q", in, got)
		}
	}
}
