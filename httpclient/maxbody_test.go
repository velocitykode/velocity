package httpclient_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/httpclient"
)

// sized answers with a body of n bytes.
func sized(n int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, strings.Repeat("x", n))
	}
}

// readAll sends req to c with opts and reads the whole body.
func readAll(t *testing.T, c *httpclient.Client, req *http.Request, opts ...httpclient.Option) (int, error) {
	t.Helper()
	resp, err := c.Do(req, opts...)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)

	return len(b), err
}

// TestMaxBodyCall checks that MaxBody caps one call above or below the client's
// MaxBody: n bytes read, one more fails with ErrTooLarge.
func TestMaxBodyCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := httpclient.DefaultConfig()
		cfg.MaxBody = 10
		tests := []struct {
			name    string
			cap     int64
			size    int
			wantErr bool
		}{
			{"above, at the cap", 20, 20, false},
			{"above, one more", 20, 21, true},
			{"below, at the cap", 5, 5, false},
			{"below, one more", 5, 6, true},
		}
		for _, tt := range tests {
			c := memClient(t, cfg, sized(tt.size))
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://cdn.test/a.png", nil)
			n, err := readAll(t, c, req, httpclient.MaxBody(tt.cap))
			if errors.Is(err, httpclient.ErrTooLarge) != tt.wantErr || n != min(tt.size, int(tt.cap)) {
				t.Errorf("%s: read %d, %v", tt.name, n, err)
			}
		}
	})
}

// TestMaxBodyCheck checks that Do refuses a cap not above zero or over
// 256 MiB, with the option's error, before anything is sent.
func TestMaxBodyCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sent atomic.Int64
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sent.Add(1) })
		c := memClient(t, httpclient.DefaultConfig(), h)
		for _, n := range []int64{0, -1, 256<<20 + 1} {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://cdn.test/", strings.NewReader("job"))
			resp, err := c.Do(req, httpclient.MaxBody(n))
			want := fmt.Sprintf("httpclient: bad MaxBody: %d bytes, want above zero and at most 268435456", n)
			if resp != nil || !errors.Is(err, httpclient.ErrMaxBody) || err.Error() != want {
				t.Errorf("MaxBody(%d) = %v; want %q", n, err, want)
			}
		}

		if sent.Load() != 0 {
			t.Errorf("%d requests sent", sent.Load())
		}
	})
}

// TestOptionsCompose checks that RetryOn, Stream and MaxBody apply together
// in any order, that the last of each wins, that a nil option is skipped,
// and that Do returns the first bad option in the order RetryOn, Stream,
// MaxBody.
func TestOptionsCompose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := httpclient.DefaultConfig()
		cfg.MaxBody = 4
		cfg.Timeout = time.Second

		// A POST given RetryOn is retried on 429, then streams past Timeout and
		// past the client cap, up to its own.
		var attempts atomic.Int64
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}

			trickle("tok ", 500*time.Millisecond, 4)(w, r)
		})
		c := memClient(t, cfg, h)
		opts := []httpclient.Option{httpclient.RetryOn(429), httpclient.Stream(time.Second, time.Hour), httpclient.MaxBody(16)}
		for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {1, 0, 2}} {
			attempts.Store(0)
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://api.test/v1/chat", bytes.NewReader([]byte("hi")))
			given := []httpclient.Option{nil}
			for _, i := range order {
				given = append(given, opts[i])
			}

			if n, err := readAll(t, c, req, given...); n != 16 || err != nil || attempts.Load() != 2 {
				t.Errorf("order %v: read %d, %v after %d attempts", order, n, err, attempts.Load())
			}
		}

		// The last MaxBody wins, either way round.
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.test/", nil)
		c = memClient(t, cfg, sized(10))
		if n, err := readAll(t, c, req, httpclient.MaxBody(5), httpclient.MaxBody(20)); n != 10 || err != nil {
			t.Errorf("MaxBody 5 then 20: read %d, %v", n, err)
		}

		if n, err := readAll(t, c, req, httpclient.MaxBody(20), httpclient.MaxBody(5)); n != 5 || !errors.Is(err, httpclient.ErrTooLarge) {
			t.Errorf("MaxBody 20 then 5: read %d, %v", n, err)
		}

		big, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://cdn.test/", nil)
		if resp, err := c.Do(big, httpclient.Stream(time.Second, time.Minute), httpclient.MaxBody(1<<62)); err != nil {
			t.Errorf("Stream with a big MaxBody = %v", err)
		} else {
			resp.Body.Close()
		}

		if _, err := c.Do(req, httpclient.MaxBody(20), httpclient.MaxBody(0)); !errors.Is(err, httpclient.ErrMaxBody) {
			t.Errorf("MaxBody 20 then 0 = %v; want ErrMaxBody", err)
		}

		// The first bad option, in check order, is the one returned.
		bad := []struct {
			opts []httpclient.Option
			want error
		}{
			{[]httpclient.Option{httpclient.RetryOn(), httpclient.Stream(0, 0), httpclient.MaxBody(0)}, httpclient.ErrRetryOn},
			{[]httpclient.Option{httpclient.Stream(0, 0), httpclient.MaxBody(0), httpclient.RetryOn()}, httpclient.ErrRetryOn},
			{[]httpclient.Option{httpclient.Stream(0, 0), httpclient.MaxBody(0)}, httpclient.ErrStream},
			{[]httpclient.Option{httpclient.MaxBody(0), httpclient.Stream(0, 0)}, httpclient.ErrStream},
			{[]httpclient.Option{httpclient.MaxBody(0), httpclient.Stream(time.Second, time.Hour)}, httpclient.ErrMaxBody},
		}
		for i, tt := range bad {
			if _, err := c.Do(req, tt.opts...); !errors.Is(err, tt.want) {
				t.Errorf("bad %d = %v; want %v", i, err, tt.want)
			}
		}
	})
}
