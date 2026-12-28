package httpclient_test

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"go.vel.build/velocity/httpclient"
)

// charge and receipt are the page's POST JSON types.
type charge struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

type receipt struct {
	ID string `json:"id"`
}

// TestNewJSON checks the body, the Content-Type and that the body can be
// made again for a retry.
func TestNewJSON(t *testing.T) {
	req, err := httpclient.NewJSON(t.Context(), http.MethodPost, "https://pay.example.com/v1/charges", charge{Amount: 1200, Currency: "usd"})
	if err != nil {
		t.Fatal(err)
	}

	b, _ := io.ReadAll(req.Body)
	again, _ := req.GetBody()
	b2, _ := io.ReadAll(again)
	want := `{"amount":1200,"currency":"usd"}`
	if string(b) != want || string(b2) != want || req.Header.Get("Content-Type") != "application/json" || req.ContentLength != int64(len(want)) {
		t.Errorf("body %s, again %s, header %v, length %d", b, b2, req.Header, req.ContentLength)
	}
}

// TestNewJSONErrors checks a value JSON cannot hold and a bad URL, which
// is not shown.
func TestNewJSONErrors(t *testing.T) {
	if _, err := httpclient.NewJSON(t.Context(), http.MethodPost, "https://x.test/", make(chan int)); err == nil || !strings.HasPrefix(err.Error(), "httpclient: encode JSON: ") {
		t.Errorf("chan = %v", err)
	}

	if _, err := httpclient.NewJSON(t.Context(), http.MethodPost, "https://x.test/%zz?token="+secret, 1); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("bad URL = %v", err)
	}
}

// TestJSON checks a POST that decodes a 2xx answer and is sent once even on
// a 503.
func TestJSON(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got []string
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got = append(got, string(b))
			if len(got) == 1 {
				w.WriteHeader(http.StatusCreated)
				io.WriteString(w, `{"id":"ch_1"}`)
				return
			}

			w.WriteHeader(http.StatusServiceUnavailable)
		})

		c := memClient(t, httpclient.DefaultConfig(), h)
		req, _ := httpclient.NewJSON(t.Context(), http.MethodPost, "https://pay.example.com/v1/charges", charge{Amount: 1200, Currency: "usd"})
		r, err := httpclient.JSON[receipt](c, req)
		if err != nil || r.ID != "ch_1" {
			t.Errorf("JSON = %+v, %v", r, err)
		}

		req, _ = httpclient.NewJSON(t.Context(), http.MethodPost, "https://pay.example.com/v1/charges", charge{})
		_, err = httpclient.JSON[receipt](c, req)
		se, ok := errors.AsType[*httpclient.StatusError](err)
		if !ok || se.Status != 503 || se.Method != "POST" || len(got) != 2 {
			t.Errorf("503 = %v after %d requests", err, len(got))
		}
	})
}

// TestJSONStatusError checks that a status that is not 2xx fails with the
// caller's method and the scheme and host that answered, without the path,
// query or user info.
func TestJSONStatusError(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new?token="+secret, http.StatusFound)
			return
		}

		http.NotFound(w, r)
	})

	c := memClient(t, httpclient.DefaultConfig(), h)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://user:"+secret+"@api.test/old?token="+secret, nil)
	_, err := httpclient.JSON[receipt](c, req)
	if err == nil || err.Error() != "httpclient: GET https://api.test: status 404" {
		t.Errorf("JSON = %v", err)
	}
}

// TestJSONBodies checks 204, a body that is not JSON, a body over MaxBody
// and a call that fails before any response.
func TestJSONBodies(t *testing.T) {
	cfg := httpclient.DefaultConfig()
	cfg.MaxBody = 16
	cfg.MaxRedirects = 0
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/none":
			w.WriteHeader(http.StatusNoContent)
		case "/bad":
			io.WriteString(w, `{"id":`)
		case "/big":
			io.WriteString(w, `{"id":"`+strings.Repeat("x", 100)+`"}`)
		case "/away":
			http.Redirect(w, r, "/none", http.StatusFound)
		}
	})

	c := memClient(t, cfg, h)
	for path, want := range map[string]func(error) bool{
		"/none": func(err error) bool { return err == nil },
		"/bad":  func(err error) bool { return err != nil && strings.HasPrefix(err.Error(), "httpclient: decode JSON: ") },
		"/big":  func(err error) bool { return errors.Is(err, httpclient.ErrTooLarge) },
		"/away": func(err error) bool { return errors.Is(err, httpclient.ErrRedirects) },
	} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.test"+path, nil)
		r, err := httpclient.JSON[receipt](c, req)
		if !want(err) || r.ID != "" {
			t.Errorf("%s: %+v, %v", path, r, err)
		}
	}
}

// TestJSONv2 checks that JSON decodes with encoding/json/v2: names match
// exactly and a repeated name is an error, where v1 would take both.
func TestJSONv2(t *testing.T) {
	for body, ok := range map[string]bool{
		`{"usd_eur":0.92}`:                 true,
		`{"USD_EUR":0.92}`:                 false,
		`{"usd_eur":0.92,"usd_eur":0.93}`:  false,
		`{"usd_eur":0.92} {"usd_eur":0.1}`: false,
	} {
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) })
		c := memClient(t, httpclient.DefaultConfig(), h)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://rates.example.com/latest", nil)
		r, err := httpclient.JSON[struct {
			USDEUR float64 `json:"usd_eur"`
		}](c, req)
		if ok != (err == nil && r.USDEUR == 0.92) {
			t.Errorf("%s: %+v, %v", body, r, err)
		}
	}
}

// TestJSONStatusErrorMethod checks that a POST answered by a 303 and then a
// 404 reports POST, the caller's method, and a request with no method GET.
func TestJSONStatusErrorMethod(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a" {
			http.Redirect(w, r, "/b", http.StatusSeeOther)
			return
		}

		http.NotFound(w, r)
	})

	c := memClient(t, httpclient.DefaultConfig(), h)
	req, _ := httpclient.NewJSON(t.Context(), http.MethodPost, "http://api.test/a", 1)
	if _, err := httpclient.JSON[receipt](c, req); err == nil || err.Error() != "httpclient: POST http://api.test: status 404" {
		t.Errorf("POST = %v", err)
	}

	req, _ = http.NewRequestWithContext(t.Context(), "", "http://api.test/b", nil)
	if _, err := httpclient.JSON[receipt](c, req); err == nil || err.Error() != "httpclient: GET http://api.test: status 404" {
		t.Errorf("no method = %v", err)
	}
}

// TestJSONStatusErrorHost checks that after a redirect to another host the
// StatusError and the log line name the host that answered.
func TestJSONStatusErrorHost(t *testing.T) {
	var out bytes.Buffer
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "a.test" {
			http.Redirect(w, r, "http://b.test/services/T01/B02/SECRET", http.StatusFound)
			return
		}

		w.WriteHeader(http.StatusInternalServerError)
	})

	cfg := httpclient.DefaultConfig()
	cfg.Retries = 0
	lg := lineLog(t, "text", &out)
	c := memClientWith(t, cfg, lg, nil, h)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://a.test/start", nil)
	_, err := httpclient.JSON[struct{}](c, req)
	if err == nil || err.Error() != "httpclient: GET http://b.test: status 500" {
		t.Errorf("JSON = %v", err)
	}

	if !strings.Contains(out.String(), "host=b.test status=500") || strings.Contains(out.String(), "SECRET") {
		t.Errorf("log = %s", out.String())
	}
}

// TestJSONErrorText checks that a decode error names the Go type and byte
// offset, never a key or value from the body.
func TestJSONErrorText(t *testing.T) {
	for body, want := range map[string]string{
		`{"/services/T/B/SECRET":"x"}`: "httpclient: decode JSON: cannot fill int at byte 24",
		`SECRET`:                       "httpclient: decode JSON: not valid JSON at byte 0",
	} {
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) })
		c := memClient(t, httpclient.DefaultConfig(), h)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.test/", nil)
		_, err := httpclient.JSON[map[string]int](c, req)
		if err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %s", body, err, want)
		}
	}
}

// rawValue reads its JSON value itself, so json wraps a read error in a
// syntax error.
type rawValue struct{}

// UnmarshalJSONFrom reads one value and drops it.
func (*rawValue) UnmarshalJSONFrom(d *jsontext.Decoder) error {
	_, err := d.ReadValue()
	return err
}

// TestJSONReadErrorKept checks that a body over the cap still matches
// ErrTooLarge when T reads its own value.
func TestJSONReadErrorKept(t *testing.T) {
	cfg := httpclient.DefaultConfig()
	cfg.MaxBody = 50
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `"`+strings.Repeat("x", 200)+`"`)
	})

	c := memClient(t, cfg, h)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.test/", nil)
	_, err := httpclient.JSON[rawValue](c, req)
	if !errors.Is(err, httpclient.ErrTooLarge) || err.Error() != "httpclient: decode JSON: httpclient: response body too large" {
		t.Errorf("JSON = %v", err)
	}
}
