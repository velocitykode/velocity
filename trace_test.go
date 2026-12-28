package velocity

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/prototest"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/trace"
)

// TestTraceFields checks that the Trace fields start a tracer that traces
// each request and posts to TraceEndpoint with TraceHeaders as binary
// protobuf, sent at Close.
func TestTraceFields(t *testing.T) {
	// A collector that keeps what it gets.
	type post struct {
		head string
		body []byte
	}
	posts := make(chan post, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		posts <- post{r.URL.Path + " " + r.Header.Get("Content-Type") + " " + r.Header.Get("Authorization") + " " + r.Header.Get("X-Team"), b}
	}))
	defer srv.Close()

	type cfg struct {
		Name          string
		TraceEndpoint string
		TraceHeaders  config.Secret
		TraceSend     []string
		TraceSlow     time.Duration
		TraceRate     int
	}

	a, err := newApp(cfg{Name: "shop", TraceEndpoint: srv.URL, TraceHeaders: config.NewSecret("Authorization=Bearer t, X-Team = core"), TraceSend: []string{"all"}, TraceSlow: time.Second})
	if err != nil {
		t.Fatal(err)
	}

	// Serve a request, then close: the trace goes out.
	a.Web.Handle("GET /hi", func(http.ResponseWriter, *http.Request) error { return nil })
	a.Web.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/hi", nil))
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	got := <-posts
	if got.head != "/v1/traces application/x-protobuf Bearer t core" {
		t.Fatalf("collector got %q", got.head)
	}

	// The body names the service and holds the route's span.
	rs := prototest.Decode(t, prototest.Decode(t, got.body).One(t, 1).B)
	res := prototest.Decode(t, rs.One(t, 1).B)
	kv := prototest.Decode(t, res.All(1)[0].B)
	val := prototest.Decode(t, kv.One(t, 2).B)
	sp := prototest.Decode(t, prototest.Decode(t, rs.One(t, 2).B).All(2)[0].B)
	if string(kv.One(t, 1).B) != "service.name" || string(val.One(t, 1).B) != "shop" || string(sp.One(t, 5).B) != "GET /hi" {
		t.Fatalf("resource %q=%q, span %q", kv.One(t, 1).B, val.One(t, 1).B, sp.One(t, 5).B)
	}

	// A bad web setting with an endpoint fails New without a panic.
	if _, err := newApp(struct {
		TraceEndpoint string
		WebAddr       string
	}{srv.URL, ""}); err == nil {
		t.Fatal("New took an empty WebAddr")
	}
}

// TestTraceNotSent checks that traces the collector refuses are a warning
// line at Close, not an error, so the app shuts down cleanly.
func TestTraceNotSent(t *testing.T) {
	// A collector that refuses every export.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	type cfg struct {
		LogStack      []string
		LogFile       string
		TraceEndpoint string
		TraceSend     []string
	}

	file := filepath.Join(t.TempDir(), "app.log")
	a, err := newApp(cfg{LogStack: []string{"file"}, LogFile: file, TraceEndpoint: srv.URL, TraceSend: []string{"all"}})
	if err != nil {
		t.Fatal(err)
	}

	// Two requests, then Close: the export fails, Close does not.
	for range 2 {
		a.Web.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/none", nil))
	}

	if err := a.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}

	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(b), `level=WARN msg="trace: traces not sent" count=2 error="trace: export: status 400"`) {
		t.Fatalf("log = %s", b)
	}
}

// TestTraceFieldErrors checks that bad Trace fields fail New with the key
// named and a header value never shown.
func TestTraceFieldErrors(t *testing.T) {
	type cfg struct {
		TraceHeaders config.Secret `env:"TRACE_HEADERS"`
		TraceSend    []string      `env:"TRACE_SEND"`
		TraceRate    int
	}

	for _, tt := range []struct {
		cfg  cfg
		want string
	}{
		{cfg{TraceHeaders: config.NewSecret("token"), TraceSend: []string{"errors"}}, `TRACE_HEADERS="[secret]"`},
		{cfg{TraceHeaders: config.NewSecret("=x"), TraceSend: []string{"errors"}}, `TRACE_HEADERS="[secret]"`},
		{cfg{TraceSend: []string{"oops"}}, `TRACE_SEND="oops"`},
		{cfg{TraceSend: []string{"errors"}, TraceRate: -1}, "field TraceRate"},
	} {
		_, err := newApp(tt.cfg)
		if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "token") {
			t.Errorf("New(%+v) = %v, want %s", tt.cfg, err, tt.want)
		}
	}
}

// TestTrace checks that Trace turns tracing on without an endpoint, takes
// the place of the endpoint's tracer, and sends at Close.
func TestTrace(t *testing.T) {
	type cfg struct {
		TraceEndpoint string
		TraceSend     []string
	}

	// Without an endpoint, Trace turns tracing on.
	spans := &testkit.Spans{}
	a, err := newApp(cfg{TraceSend: []string{"all"}})
	if err != nil {
		t.Fatal(err)
	}

	a.Trace(spans)
	a.Web.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/none", nil))
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	testkit.Find(t, spans.Wait(t, a.tracer), "GET")

	// With an endpoint, the exporter takes its place: the collector gets
	// nothing.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()

	spans = &testkit.Spans{}
	a, err = newApp(cfg{TraceEndpoint: srv.URL, TraceSend: []string{"all"}})
	if err != nil {
		t.Fatal(err)
	}

	a.Trace(spans)
	a.Web.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/none", nil))
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	testkit.Find(t, spans.Wait(t, a.tracer), "GET")
	if hits.Load() != 0 {
		t.Fatalf("collector hit %d times", hits.Load())
	}

	// A nil exporter and a closed app panic.
	for name, f := range map[string]func(){
		"nil":    func() { a.Trace(nil) },
		"closed": func() { a.Trace(spans) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: Trace did not panic", name)
				}
			}()
			f()
		}()
	}
}

// TestTraceCommand checks that a command is a trace that continues the one
// TRACEPARENT names, failed when it returns an error.
func TestTraceCommand(t *testing.T) {
	t.Setenv("TRACEPARENT", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	t.Setenv("TRACESTATE", "deploy=1")
	tr, spans := testkit.Tracer(t)
	a := &App{tracer: tr}
	fakeOut(t)

	cmds := []Command{
		{Group: "report", Name: "sales", Run: func(ctx context.Context, _ *App, _ Input) error {
			_, end := trace.Span(ctx, "step")
			end(nil)

			return nil
		}},
		{Name: "fail", Run: func(context.Context, *App, Input) error { return errors.New("no") }},
	}
	run(t, a, []string{"report", "sales"}, cmds...)
	run(t, a, []string{"fail"}, cmds...)

	got := spans.Wait(t, tr)
	migrate := testkit.Find(t, got, "report sales")
	if migrate.Failed || migrate.Parent == [8]byte{} || migrate.TraceState != "deploy=1" || testkit.Find(t, got, "step").Parent != migrate.SpanID {
		t.Fatalf("migrate = %+v", migrate)
	}

	if !testkit.Find(t, got, "fail").Failed {
		t.Fatal("failed command not marked")
	}
}

// TestAppSource checks that package queue finds an app's tracer, and none
// when tracing is off.
func TestAppSource(t *testing.T) {
	tr, _ := testkit.Tracer(t)
	if probe.AppSource(&App{}) != nil || probe.AppSource(&App{tracer: tr}) != probe.SourceOf(tr) {
		t.Fatal("AppSource did not return the app's tracer")
	}
}

// TestTraceRateZeroWarns checks that an app whose tracer sends every trace,
// TraceRate 0, logs one warning naming the setting at New, and one with a
// rate does not.
func TestTraceRateZeroWarns(t *testing.T) {
	type cfg struct {
		TraceEndpoint string
		TraceRate     int
		LogStack      []string
		LogFile       string
	}

	for _, rate := range []int{0, 10} {
		file := filepath.Join(t.TempDir(), "app.log")
		a, err := newApp(cfg{TraceEndpoint: "http://127.0.0.1:1", TraceRate: rate, LogStack: []string{"file"}, LogFile: file})
		if err != nil {
			t.Fatal(err)
		}

		a.Close()
		b, _ := os.ReadFile(file)
		if n := strings.Count(string(b), "TraceRate is 0"); n != map[int]int{0: 1, 10: 0}[rate] {
			t.Errorf("rate %d: %d warnings in %s", rate, n, b)
		}
	}
}
