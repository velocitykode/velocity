package trace

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/internal/prototest"
	"go.vel.build/velocity/internal/sqltext"
)

// TestSQLCache checks that the builder keeps each statement's text, up to
// maxStatements.
func TestSQLCache(t *testing.T) {
	b := &builder{sql: map[sqltext.Key]sqltext.Text{}}
	if b.cleanSQL("SELECT 1", "sqlite") != b.cleanSQL("SELECT 1", "sqlite") || len(b.sql) != 1 {
		t.Fatal("statement not kept")
	}

	for i := range maxStatements {
		b.sql[sqltext.Key{SQL: strings.Repeat("x", i+2)}] = sqltext.Text{}
	}

	b.cleanSQL("SELECT 2", "sqlite")
	if _, ok := b.sql[sqltext.Key{SQL: "SELECT 2", Engine: "sqlite"}]; ok || len(b.sql) != maxStatements+1 {
		t.Fatalf("cache grew past its cap: %d", len(b.sql))
	}
}

// wireSpan is a Span read back from the wire.
type wireSpan struct {
	traceID, spanID, parent []byte
	state, name             string
	kind                    uint64
	start, end              uint64
	attrs                   map[string]prototest.Field
	status                  prototest.Msg
	hasStatus               bool
}

// wireRequest is an ExportTraceServiceRequest read back from the wire.
type wireRequest struct {
	resource map[string]prototest.Field
	scope    string
	spans    []wireSpan
}

// readRequest reads body as one ExportTraceServiceRequest with one
// ResourceSpans and one ScopeSpans, failing t on any other shape.
func readRequest(t *testing.T, body []byte) wireRequest {
	t.Helper()
	req := prototest.Decode(t, body)
	rs := prototest.Decode(t, req.One(t, reqResourceSpans).B)
	res := prototest.Decode(t, rs.One(t, rsResource).B)
	ss := prototest.Decode(t, rs.One(t, rsScopeSpans).B)
	scope := prototest.Decode(t, ss.One(t, ssScope).B)

	out := wireRequest{resource: attrsOf(t, res.All(resAttributes)), scope: string(scope.One(t, scopeName).B)}
	for _, f := range ss.All(ssSpans) {
		sp := prototest.Decode(t, f.B)
		ws := wireSpan{
			traceID: sp.One(t, spanTraceID).B,
			spanID:  sp.One(t, spanSpanID).B,
			name:    string(sp.One(t, spanName).B),
			kind:    sp.One(t, spanKind).N,
			start:   sp.One(t, spanStart).N,
			end:     sp.One(t, spanEnd).N,
			attrs:   attrsOf(t, sp.All(spanAttributes)),
		}
		if sp.Has(spanParent) {
			ws.parent = sp.One(t, spanParent).B
		}

		if sp.Has(spanTraceState) {
			ws.state = string(sp.One(t, spanTraceState).B)
		}

		if ws.hasStatus = sp.Has(spanStatus); ws.hasStatus {
			ws.status = prototest.Decode(t, sp.One(t, spanStatus).B)
		}

		out.spans = append(out.spans, ws)
	}

	return out
}

// attrsOf reads KeyValue fields into a map of each key's one AnyValue
// field.
func attrsOf(t *testing.T, fields []prototest.Field) map[string]prototest.Field {
	t.Helper()
	m := map[string]prototest.Field{}
	for _, f := range fields {
		kv := prototest.Decode(t, f.B)
		val := prototest.Decode(t, kv.One(t, kvValue).B)
		if len(val) != 1 {
			t.Fatalf("AnyValue has %d fields", len(val))
		}

		m[string(kv.One(t, kvKey).B)] = val[0]
	}

	return m
}

// wantValue fails t unless f is the AnyValue field num holding n, or text
// when num is valString.
func wantValue(t *testing.T, key string, f prototest.Field, num int, n uint64, text string) {
	t.Helper()
	if f.Num != num || (num == valString && string(f.B) != text) || (num != valString && f.N != n) {
		t.Errorf("attr %s = %+v, want field %d %d %q", key, f, num, n, text)
	}
}

// TestExport checks the request the OTLP exporter posts: its path,
// headers and every field of its binary protobuf body.
func TestExport(t *testing.T) {
	// A collector that keeps the request.
	var got struct {
		path, ctype, auth string
		body              []byte
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.ctype, got.auth = r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("Authorization")
		got.body, _ = io.ReadAll(r.Body)
	}))
	defer srv.Close()

	// Export a root and a child.
	cfg := DefaultConfig()
	cfg.Endpoint, cfg.Headers, cfg.Service = srv.URL+"/", map[string]string{"Authorization": "Bearer t"}, "shop"
	o := newOTLP(cfg)
	start := time.Unix(1_800_000_000, 5)
	spans := []SpanData{
		{TraceID: [16]byte{1, 15: 9}, SpanID: [8]byte{2}, Name: "GET /", Kind: Server, Start: start, End: start.Add(time.Millisecond), Failed: true, TraceState: "k=v",
			Attrs: []slog.Attr{slog.Bool("b", true), slog.Bool("no", false), slog.Int("i", -3), slog.Uint64("u", 4), slog.Uint64("big", math.MaxUint64), slog.Float64("f", 1.5), slog.Float64("nan", math.NaN()), slog.String("s", "x"), slog.Duration("d", time.Second)}},
		{TraceID: [16]byte{1, 15: 9}, SpanID: [8]byte{3}, Parent: [8]byte{2}, Name: "SELECT", Kind: Client, Start: start, End: start},
	}
	if err := o.Export(t.Context(), spans); err != nil {
		t.Fatal(err)
	}

	if got.path != "/v1/traces" || got.ctype != "application/x-protobuf" || got.auth != "Bearer t" {
		t.Fatalf("posted to %q as %q with %q", got.path, got.ctype, got.auth)
	}

	// The resource and the scope.
	req := readRequest(t, got.body)
	wantValue(t, "service.name", req.resource["service.name"], valString, 0, "shop")
	wantValue(t, "telemetry.sdk.name", req.resource["telemetry.sdk.name"], valString, 0, "velocity")
	wantValue(t, "telemetry.sdk.language", req.resource["telemetry.sdk.language"], valString, 0, "go")
	if req.scope != "go.vel.build/velocity" || len(req.spans) != 2 {
		t.Fatalf("scope %q, %d spans", req.scope, len(req.spans))
	}

	// The root: ids as raw bytes, times in nanoseconds, a failed status.
	root := req.spans[0]
	if string(root.traceID) != string(spans[0].TraceID[:]) || string(root.spanID) != string(spans[0].SpanID[:]) || root.parent != nil {
		t.Errorf("root ids %x %x %x", root.traceID, root.spanID, root.parent)
	}

	if root.name != "GET /" || root.kind != 2 || root.state != "k=v" || root.start != 1_800_000_000_000_000_005 || root.end != 1_800_000_000_001_000_005 {
		t.Errorf("root = %+v", root)
	}

	if !root.hasStatus || root.status.One(t, statusCode).N != statusError || len(root.status) != 1 {
		t.Errorf("root status = %+v", root.status)
	}

	// Each kind of attribute.
	if len(root.attrs) != 9 {
		t.Errorf("%d attributes, want 9", len(root.attrs))
	}

	wantValue(t, "b", root.attrs["b"], valBool, 1, "")
	wantValue(t, "no", root.attrs["no"], valBool, 0, "")
	wantValue(t, "i", root.attrs["i"], valInt, math.MaxUint64-2, "")
	wantValue(t, "u", root.attrs["u"], valInt, 4, "")
	wantValue(t, "big", root.attrs["big"], valString, 0, "18446744073709551615")
	wantValue(t, "f", root.attrs["f"], valDouble, math.Float64bits(1.5), "")
	if f := root.attrs["nan"]; f.Num != valDouble || !math.IsNaN(math.Float64frombits(f.N)) {
		t.Errorf("nan = %+v", f)
	}

	wantValue(t, "s", root.attrs["s"], valString, 0, "x")
	wantValue(t, "d", root.attrs["d"], valString, 0, "1s")

	// The child: its parent, no trace state, no status.
	child := req.spans[1]
	if string(child.parent) != string(spans[0].SpanID[:]) || child.kind != 3 || child.state != "" || child.hasStatus || len(child.attrs) != 0 {
		t.Errorf("child = %+v", child)
	}

	// An endpoint that names the traces path keeps it.
	cfg.Endpoint = srv.URL + "/v1/traces"
	if newOTLP(cfg).url != srv.URL+"/v1/traces" {
		t.Fatal("traces path added twice")
	}
}

// TestExportUntrusted checks that bytes that are not UTF-8 still export as
// valid strings, and that a redirect is not followed, so Headers never
// reach another host.
func TestExportUntrusted(t *testing.T) {
	// A collector that keeps the body, and one that redirects to it.
	var body []byte
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		auth = append(auth, r.Header.Get("X-Key"))
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.Endpoint, cfg.Headers = srv.URL, map[string]string{"X-Key": "k"}
	spans := []SpanData{{Name: "GET\xff", TraceState: "k=\xff", Attrs: []slog.Attr{slog.String("url.path", "/\xff")}}}
	if err := newOTLP(cfg).Export(t.Context(), spans); err != nil {
		t.Fatal(err)
	}

	req := readRequest(t, body)
	sp := req.spans[0]
	if sp.name != "GET\uFFFD" || sp.state != "k=\uFFFD" || !strings.HasPrefix(string(req.resource["service.name"].B), "unknown_service:") {
		t.Errorf("span = %+v, service %q", sp, req.resource["service.name"].B)
	}

	wantValue(t, "url.path", sp.attrs["url.path"], valString, 0, "/\uFFFD")

	// A redirect fails the export and is not followed.
	redirect := httptest.NewServer(http.RedirectHandler(srv.URL+"/v1/traces", http.StatusTemporaryRedirect))
	defer redirect.Close()
	cfg.Endpoint = redirect.URL
	if err := newOTLP(cfg).Export(t.Context(), spans); err == nil || !strings.Contains(err.Error(), "status 307") || len(auth) != 1 {
		t.Fatalf("Export = %v, collector hit %d times", err, len(auth))
	}
}

// TestExportReuse checks that a second export sends only its own spans.
func TestExportReuse(t *testing.T) {
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, b)
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.Endpoint = srv.URL
	o := newOTLP(cfg)
	for _, name := range []string{"first", "second"} {
		if err := o.Export(t.Context(), []SpanData{{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}

	if got := readRequest(t, bodies[1]).spans; len(got) != 1 || got[0].name != "second" {
		t.Fatalf("second export = %+v", got)
	}
}

// TestExportRetry checks that a 429, 502, 503 or 504 is tried again after
// Retry-After or a backoff, and that a wait past the deadline ends it.
func TestExportRetry(t *testing.T) {
	old := retryBase
	retryBase = time.Millisecond
	t.Cleanup(func() { retryBase = old })

	// A collector that answers each status in turn, then 200.
	var mu sync.Mutex
	var answers []int
	var afters []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if len(answers) == 0 {
			return
		}

		if afters[0] != "" {
			w.Header().Set("Retry-After", afters[0])
		}

		w.WriteHeader(answers[0])
		answers, afters = answers[1:], afters[1:]
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.Endpoint = srv.URL
	o := newOTLP(cfg)
	ok := []SpanData{{Name: "x"}}

	// Each retryable status, one with Retry-After 0, ends in success.
	mu.Lock()
	answers, afters = []int{429, 502, 503, 504}, []string{"0", "", "", ""}
	mu.Unlock()
	if err := o.Export(t.Context(), ok); err != nil {
		t.Fatal(err)
	}

	// A Retry-After past the deadline ends it at once.
	mu.Lock()
	answers, afters = []int{503}, []string{"60"}
	mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	start := time.Now()
	if err := o.Export(ctx, ok); err == nil || !strings.Contains(err.Error(), "status 503") || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("Export = %v after %v", err, time.Since(start))
	}

	// A wait cut by the context's end returns both errors.
	mu.Lock()
	answers, afters = []int{503}, []string{"1"}
	mu.Unlock()
	ctx, cancel = context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	if err := o.Export(ctx, ok); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "status 503") {
		t.Fatalf("Export = %v", err)
	}
}

// TestRetryAfter checks the waits Retry-After asks for and the backoff.
func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"":                              0,
		"3":                             3 * time.Second,
		"-2":                            0,
		"soon":                          0,
		"Sat, 26 Dec 2026 12:00:10 GMT": 10 * time.Second,
		"Sat, 26 Dec 2026 11:00:00 GMT": 0,
		"3600":                          30 * time.Second,
		"9223372037":                    30 * time.Second,
		"99999999999999999999":          30 * time.Second,
		"-99999999999999999999":         0,
		"Sun, 27 Dec 2026 12:00:00 GMT": 30 * time.Second,
	} {
		if got := retryAfter(v, now); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", v, got, want)
		}
	}

	for n := range 40 {
		if d := backoff(n); d <= 0 || d > retryMax {
			t.Fatalf("backoff(%d) = %v", n, d)
		}
	}
}

// isRefused reports whether err is an export refused for good.
func isRefused(err error) bool {
	_, ok := errors.AsType[refused](err)
	return ok
}

// TestExportFails checks each way an export fails.
func TestExportFails(t *testing.T) {
	// A collector that refuses.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	// A 400 is not tried again.
	ok := []SpanData{{Name: "x"}}
	cfg := DefaultConfig()
	cfg.Endpoint = srv.URL
	if err := newOTLP(cfg).Export(t.Context(), ok); !isRefused(err) || !strings.Contains(err.Error(), "status 400") || hits.Load() != 1 {
		t.Fatalf("Export = %v after %d tries", err, hits.Load())
	}

	// No collector is tried until the time runs out; a canceled context
	// stops at once.
	srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := newOTLP(cfg).Export(ctx, ok); err == nil {
		t.Fatal("Export reached a closed server")
	}

	done, stop := context.WithCancel(t.Context())
	stop()
	if err := newOTLP(cfg).Export(done, ok); !errors.Is(err, context.Canceled) {
		t.Fatalf("Export = %v, want canceled", err)
	}

	bad := &otlp{url: "http://a b", hc: http.DefaultClient}
	if err := bad.Export(context.Background(), ok); !isRefused(err) || errors.Unwrap(err) == nil {
		t.Fatal("Export took a bad URL")
	}
}
