package ai

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/trace"
	"go.vel.build/velocity/webtest"
)

// TestServe streams a turn to a browser: the events in order, their data
// without tool arguments or results, and the turn Serve returns.
func TestServe(t *testing.T) {
	r := newRig(t, nil, calls("t", `{"secret":1}`), text("Hi there"))
	tl := Tool{Name: "t", Input: RawSchema([]byte(`{"type":"object","properties":{"secret":{"type":"integer"}}}`)), Run: func(context.Context, ToolCall) (any, error) { return "SECRET result", nil }}
	got := make(chan *Result[string], 1)
	r.app.Web.Handle("GET /chat", func(w http.ResponseWriter, req *http.Request) error {
		res, err := Stream[string](req.Context(), r.c, Agent{Tools: []Tool{tl}}, User("x")).Serve(w, req)
		got <- res

		return err
	})

	s := webtest.New(t, r.app.Web).Stream("/chat")
	if s.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("header = %v", s.Header())
	}

	var lines []string
	for range 5 {
		e := s.Next()
		lines = append(lines, e.Name+" "+e.Data)
	}

	all := strings.Join(lines, "\n")
	if !strings.HasPrefix(lines[0], `tool_call {"id":"`) || !strings.Contains(lines[0], `"name":"t"`) || !strings.Contains(lines[1], `"error":false`) ||
		lines[2] != `text {"text":"Hi "}` || lines[3] != `text {"text":"there"}` || lines[4] != `done {"stop":"done","usage":{"input":6,"output":3}}` ||
		strings.Contains(all, "SECRET") || strings.Contains(all, "secret") {
		t.Fatalf("events =\n%s", all)
	}

	if res := <-got; res.Output != "Hi there" {
		t.Fatalf("res = %+v", res)
	}
}

// flushWriter is a ResponseWriter that keeps what it is sent and can fail.
type flushWriter struct {
	mu     sync.Mutex
	h      http.Header
	b      bytes.Buffer
	fail   error
	status int
}

func (f *flushWriter) Header() http.Header { return f.h }

func (f *flushWriter) WriteHeader(status int) { f.status = status }

func (f *flushWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return 0, f.fail
	}

	return f.b.Write(p)
}

func (f *flushWriter) Flush() {}

func (f *flushWriter) String() string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.b.String()
}

// serve runs Serve on a held turn of r with w and returns how it ended.
func serve(t *testing.T, r *rig, ctx context.Context, w http.ResponseWriter) (*Result[string], error) {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/chat", nil)

	return Stream[string](ctx, r.c, Agent{}, User("x")).Serve(w, req)
}

// TestServeHeartbeat checks comment lines while the model is quiet, and
// that a client gone ends the turn.
func TestServeHeartbeat(t *testing.T) {
	r := newRig(t, map[string]any{"AIHeartbeat": 5 * time.Millisecond})
	r.f.hold = true
	w := &flushWriter{h: http.Header{}}
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		for !strings.Contains(w.String(), ":\n:\n") {
			time.Sleep(time.Millisecond)
		}

		cancel()
	}()

	res, err := serve(t, r, ctx, w)
	if !errors.Is(err, context.Canceled) || res == nil || w.status != 200 || !strings.Contains(w.String(), ":\n:\n") {
		t.Fatalf("serve = %+v, %v, %d, %q", res, err, w.status, w.String())
	}
}

// TestServeFails checks the error event of a failed turn and of a
// shutdown: status and title, never the text.
func TestServeFails(t *testing.T) {
	r := newRig(t, nil, answer{err: errors.New("SECRET boom")})
	w := &flushWriter{h: http.Header{}}
	if _, err := serve(t, r, t.Context(), w); err == nil || !strings.Contains(w.String(), `data: {"status":500,"title":"internal server error"}`) || strings.Contains(w.String(), "SECRET") {
		t.Fatalf("failed = %v, %q", err, w.String())
	}

	r = newRig(t, nil)
	r.f.hold = true
	ctx, stop := context.WithCancel(t.Context())
	r.c.ctx = ctx
	time.AfterFunc(5*time.Millisecond, stop)
	w = &flushWriter{h: http.Header{}}
	if res, err := serve(t, r, t.Context(), w); !errors.Is(err, ErrShutdown) || res == nil || !strings.Contains(w.String(), `{"status":503,"title":"unavailable"}`) {
		t.Fatalf("shutdown = %v, %q", err, w.String())
	}
}

// TestServeWriteFails checks that a write that fails ends Serve and its
// turn, and a flush that fails too.
func TestServeWriteFails(t *testing.T) {
	r := newRig(t, nil, text("a b c d"))
	gone := errors.New("client gone")
	w := &flushWriter{h: http.Header{}, fail: gone}
	if _, err := serve(t, r, t.Context(), w); !errors.Is(err, gone) {
		t.Fatalf("write = %v", err)
	}

	// A writer that cannot flush.
	r = newRig(t, nil, text("a"))
	rec := noFlush{httptest.NewRecorder()}
	if _, err := serve(t, r, t.Context(), rec); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("flush = %v", err)
	}
}

// noFlush hides the recorder's Flush.
type noFlush struct{ w *httptest.ResponseRecorder }

func (n noFlush) Header() http.Header         { return n.w.Header() }
func (n noFlush) Write(p []byte) (int, error) { return n.w.Write(p) }
func (n noFlush) WriteHeader(s int)           { n.w.WriteHeader(s) }

// TestEventJSON checks the data of each kind, an error one included.
func TestEventJSON(t *testing.T) {
	for e, want := range map[*Event]string{
		{Kind: KindText, Text: "a"}: `{"text":"a"}`,
		{Kind: KindCall, Call: &ToolCall{ID: "1", Name: "n", Input: []byte(`{"x":1}`)}}:    `{"id":"1","name":"n"}`,
		{Kind: KindResult, Result: &ToolResult{Call: "1", Content: "secret", Error: true}}: `{"id":"1","error":true}`,
		{Kind: KindDone, Stop: StopDone}: `{"stop":"done","usage":{"input":0,"output":0}}`,
		{Kind: KindError}:                `{}`,
	} {
		if b, err := e.MarshalJSON(); err != nil || string(b) != want {
			t.Errorf("%s = %s, want %s", e.Kind, b, want)
		}
	}
}

// TestServeTrace checks that a served turn's spans sit under a root of
// their own, named ai stream, in the request's trace.
func TestServeTrace(t *testing.T) {
	r := newRig(t, map[string]any{"TraceSend": []string{"all"}, "TraceRate": 0}, text("ok"))
	exp := &spans{}
	r.app.Trace(exp)
	r.app.Web.Handle("GET /chat", func(w http.ResponseWriter, req *http.Request) error {
		_, err := Stream[string](req.Context(), r.c, Agent{Name: "a"}, User("x")).Serve(w, req)

		return err
	})

	s := webtest.New(t, r.app.Web).Stream("/chat")
	s.Next()
	s.Next()
	s.Close()
	r.app.Close()

	exp.mu.Lock()
	defer exp.mu.Unlock()
	var req, run, agent *trace.SpanData
	for i, sd := range exp.got {
		switch sd.Name {
		case "GET /chat":
			req = &exp.got[i]
		case "ai stream":
			run = &exp.got[i]
		case "invoke_agent a":
			agent = &exp.got[i]
		}
	}

	if req == nil || run == nil || agent == nil || run.TraceID != req.TraceID || run.Parent != req.SpanID || agent.Parent != run.SpanID {
		t.Fatalf("spans = %+v", exp.got)
	}
}

// panicky is a provider whose Send panics.
type panicky struct{ fake }

func (*panicky) Send(context.Context, Request) iter.Seq2[Chunk, error] { panic("driver bug") }

// TestServePanic checks that a panic in the turn goes on in the handler's
// goroutine, after the turn's goroutine ended.
func TestServePanic(t *testing.T) {
	r := newRig(t, nil)
	c, err := NewClient(r.app, &panicky{})
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if p := recover(); p != "driver bug" {
			t.Fatalf("recovered %v", p)
		}
	}()

	serve(t, &rig{app: r.app, c: c}, t.Context(), &flushWriter{h: http.Header{}})
	t.Fatal("Serve returned")
}

// deadlineWriter refuses a write deadline.
type deadlineWriter struct{ flushWriter }

func (*deadlineWriter) SetWriteDeadline(time.Time) error { return errors.New("no deadline") }

// TestServeDeadline checks that a write deadline that cannot be set ends
// Serve.
func TestServeDeadline(t *testing.T) {
	r := newRig(t, nil, text("a"))
	if _, err := serve(t, r, t.Context(), &deadlineWriter{flushWriter{h: http.Header{}}}); err == nil || !strings.Contains(err.Error(), "no deadline") {
		t.Fatalf("deadline = %v", err)
	}
}
