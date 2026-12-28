package web_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/web"
)

// TestTraceStateTrust checks that an inbound tracestate is kept only from a
// trusted proxy, while the traceparent's ids link the trace either way.
func TestTraceStateTrust(t *testing.T) {
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "error"}, io.Discard)
	cfg := web.DefaultConfig()
	cfg.Proxies = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	r, err := web.New(cfg, lg)
	if err != nil {
		t.Fatal(err)
	}

	tr, spans := testkit.Tracer(t)
	r.Trace(tr)
	r.Handle("GET /x", func(http.ResponseWriter, *http.Request) error { return nil })
	for _, peer := range []string{"192.0.2.1:1234", "203.0.113.9:1234"} {
		req := httptest.NewRequest("GET", "/x", nil)
		req.RemoteAddr = peer
		req.Header.Set("Traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
		req.Header.Set("Tracestate", "vendor=secret")
		r.ServeHTTP(httptest.NewRecorder(), req)
	}

	got := spans.Wait(t, tr)
	if len(got) != 2 || got[0].TraceState != "vendor=secret" || got[1].TraceState != "" || got[1].Parent == [8]byte{} {
		t.Fatalf("spans = %+v", got)
	}
}
