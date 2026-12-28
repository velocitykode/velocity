package probe

import (
	"context"
	"errors"
	"testing"

	"go.vel.build/velocity/internal/span"
)

// TestOff checks that nothing is reported without a reader or a source.
func TestOff(t *testing.T) {
	ctx := context.Background()
	if c, root := Begin(ctx, nil, Request, "", ""); c != ctx || root.Valid() {
		t.Fatal("Begin reported with no source")
	}

	var root Root
	root.End("", 200, CodeOf(nil))

	op := Start(ctx, DB, "SELECT 1", "sqlite", nil)
	op.End(0, nil)
	if op.Valid() || op.Inside(ctx) != ctx {
		t.Fatal("Start reported outside a trace")
	}

	if p, s := op.Traceparent(); p != "" || s != "" {
		t.Fatalf("Traceparent = %q %q", p, s)
	}
}

// TestErrorKind checks the kind an event shows for an error.
func TestErrorKind(t *testing.T) {
	for err, want := range map[error]string{nil: "", errors.New("x"): "error", context.DeadlineExceeded: "timeout", context.Canceled: "canceled"} {
		if got := ErrorKind(err); got != want {
			t.Errorf("ErrorKind(%v) = %q, want %q", err, got, want)
		}
	}
}

// TestRoots checks the source, a request and a command root, the work inside them and
// their ids, as the trace reader gets them.
func TestRoots(t *testing.T) {
	src := span.NewSink(4)
	defer src.Close()

	// Package trace sets SinkOf; stand in for it.
	old := span.SinkOf
	span.SinkOf = func(any) *span.Sink { return src }
	t.Cleanup(func() { span.SinkOf = old })
	if !On() || SourceOf(nil) != src {
		t.Fatal("On false with a source, or a source for nil")
	}

	// A request with one SQL statement under an app span.
	ctx, root := Begin(t.Context(), src, Request, "", "")
	root.Request("GET", "/", "id1")
	app := Start(ctx, App, "step", "", nil)
	sql := Start(app.Inside(ctx), DB, "SELECT 1", "sqlite", nil)
	sql.End(0, errors.New("no"))
	app.End(0, nil)
	if p, _ := sql.Traceparent(); len(p) != 55 {
		t.Fatalf("Traceparent = %q", p)
	}

	id, _, ok := IDs(ctx)
	if !ok || len(root.TraceID()) != 32 {
		t.Fatalf("ids %x %v", id, ok)
	}

	if _, _, ok := IDs(Untraced(ctx)); ok {
		t.Fatal("Untraced has ids")
	}

	root.End("GET /", 500, Panic)
	rec := <-src.Queue
	slots := rec.Slots()
	if rec.Pattern != "GET /" || rec.Status != 500 || rec.Code != Panic || rec.RequestID != "id1" || len(slots) != 2 || slots[1].Parent != 0 || slots[1].Code != CodeOf(errors.New("x")) {
		t.Fatalf("rec = %+v", rec)
	}

	// A command keeps its name.
	_, root = Begin(t.Context(), src, Command, "", "")
	root.Command("db migrate")
	root.End("", 0, CodeOf(nil))
	if rec := <-src.Queue; rec.Name != "db migrate" || rec.Kind != Command {
		t.Fatalf("command rec = %+v", rec)
	}

	// A job's try keeps its name, id and try.
	_, root = Begin(t.Context(), src, Job, "", "")
	root.Job("welcome_mail", 42, 2)
	root.End("", 0, CodeOf(nil))
	if rec := <-src.Queue; rec.Name != "welcome_mail" || rec.JobID != 42 || rec.Attempt != 2 || rec.Kind != Job {
		t.Fatalf("job rec = %+v", rec)
	}
	// A WebSocket message keeps its channel and event.
	_, root = Begin(t.Context(), src, Message, "", "")
	root.Message("chat", "say")
	root.End("", 200, CodeOf(nil))
	if rec := <-src.Queue; rec.Channel != "chat" || rec.Name != "say" || rec.Kind != Message {
		t.Fatalf("message rec = %+v", rec)
	}

	// An MCP request served over stdio is named by method and target, or
	// method alone, and keeps its id and version.
	for target, want := range map[string]string{"deploy": "tools/call deploy", "": "tools/call"} {
		_, root = Begin(t.Context(), src, MCP, "", "")
		root.MCP("tools/call", target, "7", "2026-07-28")
		root.End("", 0, CodeOf(nil))
		if rec := <-src.Queue; rec.Name != want || rec.Kind != MCP || rec.RequestID != "7" || rec.Version != "2026-07-28" {
			t.Fatalf("mcp rec = %+v", rec)
		}
	}

	// The zero Root takes every name and reports nothing.
	var zero Root
	zero.MCP("tools/list", "", "1", "")
	zero.Request("GET", "/", "1")
	zero.Command("serve")
	zero.Message("chat", "note")
	zero.Job("mail", 1, 1)
	if zero.TraceID() != "" {
		t.Fatalf("zero TraceID = %q", zero.TraceID())
	}
}

// TestRun checks a run root that continues the trace of its request, and
// a span's end args.
func TestRun(t *testing.T) {
	src := span.NewSink(4)
	defer src.Close()

	// Outside a trace there is no parent, and the zero Root takes a name.
	if p, s := Parent(t.Context()); p != "" || s != "" {
		t.Fatalf("Parent = %q %q", p, s)
	}

	var zero Root
	zero.Run("ai stream")

	// A request's root is the parent of the run's root.
	ctx, req := Begin(t.Context(), src, Request, "", "")
	p, s := Parent(ctx)
	rctx, run := Begin(t.Context(), src, Run, p, s)
	run.Run("ai stream")
	op := Start(rctx, Model, "chat m", "", []any{"gen_ai.request.model", "m"})
	op.End(0, nil, "gen_ai.usage.input_tokens", 3)
	req.End("POST /chat", 200, CodeOf(nil))
	run.End("", 0, CodeOf(nil))

	<-src.Queue
	rec := <-src.Queue
	if rec.Kind != Run || rec.Name != "ai stream" || rec.TraceHex() != req.TraceID() || len(rec.Slots()) != 1 || len(rec.Slots()[0].Args) != 4 {
		t.Fatalf("run rec = %+v", rec)
	}
}
