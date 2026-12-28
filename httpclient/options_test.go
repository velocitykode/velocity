package httpclient_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/httpclient"
)

// TestOptionsStayOnTheCall checks that a request built later from the same
// context as a call given MaxBody, Stream and RetryOn gets the client's own
// limits: Config.MaxBody, Timeout and no retry of a POST.
func TestOptionsStayOnTheCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var posts atomic.Int32
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/export", "/big":
				io.WriteString(w, strings.Repeat("x", 8<<10))
			case "/slow":
				select {
				case <-time.After(1500 * time.Millisecond):
					io.WriteString(w, "late")
				case <-r.Context().Done():
				}
			case "/charge":
				posts.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})

		cfg := httpclient.DefaultConfig()
		cfg.MaxBody = 1 << 10
		cfg.Timeout = time.Second
		c := memClient(t, cfg, h)

		// The call with options: a big download, a long stream, a retry.
		first, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.test/export", nil)
		resp, err := c.Do(first, httpclient.MaxBody(64<<20), httpclient.Stream(10*time.Second, time.Hour), httpclient.RetryOn(503))
		if err != nil {
			t.Fatal(err)
		}

		if b, err := io.ReadAll(resp.Body); len(b) != 8<<10 || err != nil {
			t.Fatalf("the call with options read %d bytes, %v", len(b), err)
		}
		resp.Body.Close()
		ctx := first.Context()

		// Later calls built from its context.
		big, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://api.test/big", nil)
		resp, err = c.Do(big)
		if err != nil {
			t.Fatal(err)
		}

		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if len(b) != 1<<10 || !errors.Is(err, httpclient.ErrTooLarge) {
			t.Errorf("GET /big read %d bytes, %v; want 1024, ErrTooLarge", len(b), err)
		}

		start := time.Now()
		slow, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://api.test/slow", nil)
		_, err = c.Do(slow)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != cfg.Timeout {
			t.Errorf("GET /slow: %v after %v; want a deadline error after %v", err, time.Since(start), cfg.Timeout)
		}

		post, _ := httpclient.NewJSON(ctx, http.MethodPost, "http://api.test/charge", map[string]int{"cents": 1})
		resp, err = c.Do(post)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()

		if posts.Load() != 1 || resp.StatusCode != 503 {
			t.Errorf("POST /charge: %d after %d sends; want 503 after 1", resp.StatusCode, posts.Load())
		}
	})
}
