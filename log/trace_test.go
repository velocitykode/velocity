package log_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.vel.build/velocity/internal/span"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
)

// TestTraceIDs checks that a line inside a trace carries trace_id and
// span_id after the pairs, and a line outside one does not.
func TestTraceIDs(t *testing.T) {
	var out bytes.Buffer
	r, l := testkit.LoggedRouter(t, &out)
	tr, spans := testkit.Tracer(t)
	r.Trace(tr)
	r.Handle("GET /", func(_ http.ResponseWriter, req *http.Request) error {
		l.Info(req.Context(), "inside")
		return nil
	})

	// One line inside the request, one outside.
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	l.Info(context.Background(), "outside")

	root := testkit.Find(t, spans.Wait(t, tr), "GET /")
	want := `"request_id":"` + hex.EncodeToString(root.TraceID[:]) + `","trace_id":"` + hex.EncodeToString(root.TraceID[:]) + `","span_id":"` + hex.EncodeToString(root.SpanID[:]) + `"}`
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], want) || strings.Contains(lines[1], "trace_id") {
		t.Fatalf("lines:\n%s\nwant first to end %s", out.String(), want)
	}

	// A traced context without pairs, such as a command's, gets the ids
	// alone.
	var plain bytes.Buffer
	pl, err := log.NewWriter(log.DefaultConfig(), &plain)
	if err != nil {
		t.Fatal(err)
	}

	sink := span.NewSink(1)
	defer sink.Close()
	ctx, _ := sink.Start(t.Context(), span.Command, "", "")
	pl.Info(ctx, "x")
	if !strings.Contains(plain.String(), "msg=x trace_id=") {
		t.Fatalf("line = %s", plain.String())
	}
}
