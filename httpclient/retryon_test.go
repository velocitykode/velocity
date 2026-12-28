package httpclient_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/httpclient"
)

// post sends a POST of body to c, given RetryOn with statuses, and returns
// the final status.
func post(t *testing.T, c *httpclient.Client, body []byte, statuses ...int) (int, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://api.test/v1/jobs", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	resp, err := c.Do(req, httpclient.RetryOn(statuses...))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	return resp.StatusCode, nil
}

// TestRetryOnPost checks that a POST given RetryOn is retried on a listed status,
// 429 or 529, and not on 500 or another status it does not list.
func TestRetryOnPost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tests := []struct {
			name     string
			statuses []int
			listed   []int
			want     int
			attempts int
		}{
			{"429 then 200", []int{429, 200}, []int{429}, 200, 2},
			{"529 listed", []int{529, 529, 200}, []int{429, 529}, 200, 3},
			{"500 not listed", []int{500, 200}, []int{429, 529}, 500, 1},
			{"503 not listed", []int{503, 200}, []int{429}, 503, 1},
		}
		for _, tt := range tests {
			rec := &recorder{statuses: tt.statuses}
			c := memClient(t, httpclient.DefaultConfig(), rec)
			status, err := post(t, c, []byte("job"), tt.listed...)
			if err != nil || status != tt.want || rec.count() != tt.attempts {
				t.Errorf("%s: %d, %v after %d; want %d after %d", tt.name, status, err, rec.count(), tt.want, tt.attempts)
			}
		}

		// Without RetryOn, a POST is sent once.
		rec := &recorder{statuses: []int{429, 200}}
		c := memClient(t, httpclient.DefaultConfig(), rec)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://api.test/v1/jobs", strings.NewReader("job"))
		resp, err := c.Do(req)
		if err != nil || resp.StatusCode != 429 || rec.count() != 1 {
			t.Errorf("POST without RetryOn: %v after %d", err, rec.count())
		}

		resp.Body.Close()
	})
}

// TestRetryOnBody checks that each retry sends the body again, byte for
// byte, a PATCH included.
func TestRetryOnBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := []byte("{\"n\":1}\x00\xff\r\n")
		rec := &recorder{statuses: []int{429, 429, 200}}
		c := memClient(t, httpclient.DefaultConfig(), rec)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPatch, "http://api.test/v1/jobs/1", bytes.NewReader(body))
		resp, err := c.Do(req, httpclient.RetryOn(429))
		if err != nil || resp.StatusCode != 200 || len(rec.bodies) != 3 {
			t.Fatalf("PATCH: %v after %d", err, rec.count())
		}

		resp.Body.Close()
		for i, b := range rec.bodies {
			if b != string(body) {
				t.Errorf("attempt %d body %q, want %q", i+1, b, body)
			}
		}
	})
}

// TestRetryOnDropped checks that a POST given RetryOn is not sent again when the
// connection drops after it went out, as the server may have run it.
func TestRetryOnDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			n++
			mu.Unlock()
			io.ReadAll(r.Body)
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		})

		c := memClient(t, httpclient.DefaultConfig(), h)
		if _, err := post(t, c, []byte("job"), 429, 502, 503); err == nil || n != 1 {
			t.Errorf("POST = %v after %d; want an error after 1", err, n)
		}

		// A GET given RetryOn still retries a drop, as GET is idempotent.
		n = 0
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.test/", nil)
		if _, err := c.Do(req, httpclient.RetryOn(429)); err == nil || n != httpclient.DefaultConfig().Retries+1 {
			t.Errorf("GET = %v after %d", err, n)
		}
	})
}

// TestRetryOnRedirect checks that a POST given RetryOn is not sent again when a
// listed status answers the request a redirect led to: the server ran the
// POST before it redirected.
func TestRetryOnRedirect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		posts, gets := 0, 0
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()

			if r.Method == http.MethodPost {
				posts++
				http.Redirect(w, r, "/v1/jobs/1", http.StatusSeeOther)
				return
			}

			gets++
			w.WriteHeader(http.StatusTooManyRequests)
		})

		c := memClient(t, httpclient.DefaultConfig(), h)
		status, err := post(t, c, []byte("job"), 429)
		if err != nil || status != 429 || posts != 1 || gets != 1 {
			t.Errorf("POST = %d, %v; %d posts, %d gets; want 429, one each", status, err, posts, gets)
		}
	})
}

// TestRetryOnRetryAfter checks that a POST given RetryOn waits the Retry-After a
// listed status asks for.
func TestRetryOnRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := &recorder{statuses: []int{429, 200}, header: http.Header{"Retry-After": {"3"}}}
		c := memClient(t, httpclient.DefaultConfig(), rec)
		status, err := post(t, c, []byte("job"), 429)
		if err != nil || status != 200 || rec.count() != 2 {
			t.Fatalf("POST: %d, %v after %d", status, err, rec.count())
		}

		if gap := rec.times[1].Sub(rec.times[0]); gap != 3*time.Second {
			t.Errorf("waited %s, want 3s", gap)
		}
	})
}

// TestRetryOnDeadline checks that Timeout stops the retries: a wait that
// does not fit in the time left returns the last response instead.
func TestRetryOnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := httpclient.DefaultConfig()
		cfg.Timeout = 5 * time.Second
		rec := &recorder{statuses: []int{429, 429, 200}, header: http.Header{"Retry-After": {"3"}}}
		c := memClient(t, cfg, rec)
		status, err := post(t, c, []byte("job"), 429)
		if err != nil || status != 429 || rec.count() != 2 {
			t.Errorf("POST: %d, %v after %d; want 429 after 2", status, err, rec.count())
		}
	})
}

// TestRetryOnReplaces checks that for an idempotent method RetryOn's list
// takes the place of the default statuses.
func TestRetryOnReplaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for status, attempts := range map[int]int{503: 1, 529: 2} {
			rec := &recorder{statuses: []int{status, 200}}
			c := memClient(t, httpclient.DefaultConfig(), rec)
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.test/", nil)
			resp, err := c.Do(req, httpclient.RetryOn(529))
			if err != nil || rec.count() != attempts {
				t.Errorf("GET on %d: %v after %d, want %d", status, err, rec.count(), attempts)
			}

			resp.Body.Close()
		}
	})
}

// TestRetryOnRefused checks that Do sends nothing for a call given a RetryOn
// it cannot keep.
func TestRetryOnRefused(t *testing.T) {
	rec := &recorder{statuses: []int{200}}
	c := memClient(t, httpclient.DefaultConfig(), rec)
	newReq := func(body io.Reader) *http.Request {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://api.test/", body)
		return req
	}

	tests := map[string]struct {
		req *http.Request
		opt httpclient.Option
	}{
		"no status":     {newReq(nil), httpclient.RetryOn()},
		"status 99":     {newReq(nil), httpclient.RetryOn(429, 99)},
		"status 201":    {newReq(nil), httpclient.RetryOn(429, 201)},
		"status 399":    {newReq(nil), httpclient.RetryOn(399)},
		"status 600":    {newReq(nil), httpclient.RetryOn(600)},
		"one-shot body": {newReq(io.MultiReader(strings.NewReader("job"))), httpclient.RetryOn(429)},
	}
	for name, tt := range tests {
		if _, err := c.Do(tt.req, tt.opt); !errors.Is(err, httpclient.ErrRetryOn) {
			t.Errorf("%s: %v; want ErrRetryOn", name, err)
		}
	}

	// A 1xx, 2xx or 3xx never means the server did no work.
	want := "httpclient: bad RetryOn: statuses [201], want 400-599"
	if _, err := c.Do(newReq(nil), httpclient.RetryOn(201)); err == nil || err.Error() != want {
		t.Errorf("RetryOn 201 = %v; want %q", err, want)
	}

	if rec.count() != 0 {
		t.Errorf("%d requests sent, want 0", rec.count())
	}

	// The statuses are RetryOn's own copy.
	statuses := []int{429}
	opt := httpclient.RetryOn(statuses...)
	statuses[0] = 600
	if resp, err := c.Do(newReq(nil), opt); err != nil {
		t.Errorf("after the caller's slice changed: %v", err)
	} else {
		resp.Body.Close()
	}
}
