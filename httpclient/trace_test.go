package httpclient_test

import (
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/testkit"
)

// TestTrace checks that a call inside a trace is a span, that its request
// carries traceparent naming that span, and that a 5xx or an error fails it.
func TestTrace(t *testing.T) {
	// A server that keeps the trace headers it gets.
	var parents, states []string
	srv := newServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parents, states = append(parents, r.Header.Get("Traceparent")), append(states, r.Header.Get("Tracestate"))
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))

	cfg := httpclient.DefaultConfig()
	cfg.Allow, cfg.Retries = loopback, 0
	c, err := httpclient.New(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// A traced route that calls the server three ways.
	tr, spans := testkit.Tracer(t)
	r := testkit.Router(t)
	r.Trace(tr)
	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
		for _, p := range []string{"/ok", "/fail"} {
			resp, err := c.Get(req.Context(), srv.URL+p)
			if err != nil {
				return err
			}

			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}

		// A request with its own traceparent keeps it.
		own, _ := http.NewRequestWithContext(req.Context(), "GET", srv.URL+"/own", nil)
		own.Header.Set("traceparent", "00-11111111111111111111111111111111-2222222222222222-01")
		resp, err := c.Do(own)
		if err != nil {
			return err
		}

		resp.Body.Close()
		c.Get(req.Context(), "http://127.0.0.1:1/down")

		return nil
	})

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	req.Header.Set("Tracestate", "vendor=1")
	r.ServeHTTP(httptest.NewRecorder(), req)
	got := spans.Wait(t, tr)

	// Each call is a span under the request; the first two carry its id.
	if len(got) != 5 {
		t.Fatalf("spans = %d, want 5", len(got))
	}

	root, ok, fail, own, down := got[0], got[1], got[2], got[3], got[4]
	if ok.Name != "GET" || ok.Parent != root.SpanID || ok.Failed || testkit.Attr(ok, "http.response.status_code").Int64() != 200 || !strings.HasPrefix(testkit.Attr(ok, "server.address").String(), "127.0.0.1:") {
		t.Fatalf("ok = %+v", ok)
	}

	if !fail.Failed || own.Failed || !down.Failed {
		t.Fatalf("fail %v own %v down %v", fail.Failed, own.Failed, down.Failed)
	}

	want := "00-0af7651916cd43dd8448eb211c80319c-" + hex.EncodeToString(ok.SpanID[:]) + "-01"
	// The client's tracestate stays behind: the request did not come
	// through a trusted proxy.
	if len(parents) != 3 || parents[0] != want || states[0] != "" || parents[2] != "00-11111111111111111111111111111111-2222222222222222-01" {
		t.Fatalf("traceparents %q, tracestates %q; want first %q", parents, states, want)
	}

}
