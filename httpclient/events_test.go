package httpclient_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"go.vel.build/velocity/event"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/testkit"
)

// TestEvents checks Call before each call, without the query, an error
// that stops the call, and Called after with status, attempts and error.
func TestEvents(t *testing.T) {
	srv := newServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fail":
			w.WriteHeader(http.StatusBadGateway)
		case "/hop":
			http.Redirect(w, r, "/blocked", http.StatusFound)
		}
	}))

	cfg := httpclient.DefaultConfig()
	cfg.Allow, cfg.Retries = loopback, 0
	c, err := httpclient.New(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Calls to /blocked are refused.
	blocked := errors.New("blocked")
	var calls []httpclient.Call
	var called testkit.Got[httpclient.Called]
	stop := testkit.Events(t,
		event.Before(func(_ context.Context, c httpclient.Call) error {
			calls = append(calls, c)
			if c.Path == "/blocked" {
				return blocked
			}

			return nil
		}),
		called.Listener(),
	)

	for _, p := range []string{"/ok?token=s3cret", "/fail"} {
		resp, err := c.Get(t.Context(), srv.URL+p)
		if err != nil {
			t.Fatal(err)
		}

		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	if _, err := c.Get(t.Context(), srv.URL+"/blocked"); err != blocked {
		t.Fatalf("Get = %v, want blocked", err)
	}

	// A redirect to /blocked is stopped at the hop.
	if _, err := c.Get(t.Context(), srv.URL+"/hop"); !errors.Is(err, blocked) {
		t.Fatalf("Get through a redirect = %v, want blocked", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c.Get(ctx, srv.URL+"/ok")
	stop()

	if len(calls) != 6 || calls[4].Path != "/blocked" || calls[0].Method != "GET" || calls[0].Path != "/ok" || calls[0].Host == "" {
		t.Fatalf("calls %+v", calls)
	}

	got := called.List()
	if len(got) != 4 || got[0].Status != 200 || got[0].Attempts != 1 || got[0].Error != "" || got[0].Host != calls[0].Host || got[1].Status != 502 || got[2].Error != "error" || got[3].Error != "canceled" || got[3].Status != 0 {
		t.Fatalf("called %+v", got)
	}
}
