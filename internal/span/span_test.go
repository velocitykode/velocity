package span

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"
)

// parent is a valid traceparent and its parts.
const (
	parent   = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	parentID = "0af7651916cd43dd8448eb211c80319c"
)

// started returns a sink and a context with a fresh request trace in it.
func started(t *testing.T) (*Sink, context.Context, *Recorder) {
	t.Helper()
	s := NewSink(4)
	t.Cleanup(s.Close)
	ctx, r := s.Start(t.Context(), Request, "", "")

	return s, ctx, r
}

// TestCode checks the names of the codes and the code of each error.
func TestCode(t *testing.T) {
	names := map[Code]string{OK: "ok", Failed: "error", Timeout: "timeout", Canceled: "canceled", Panic: "panic"}
	for c, want := range names {
		if c.String() != want {
			t.Errorf("%d.String() = %q, want %q", c, c, want)
		}
	}

	errs := map[error]Code{nil: OK, errors.New("x"): Failed, fmt.Errorf("w: %w", context.DeadlineExceeded): Timeout, context.Canceled: Canceled}
	for err, want := range errs {
		if got := CodeOf(err); got != want {
			t.Errorf("CodeOf(%v) = %v, want %v", err, got, want)
		}
	}
}

// TestOff checks that nothing is recorded while no tracer runs, even with
// a node in the context.
func TestOff(t *testing.T) {
	s, ctx, _ := started(t)
	s.Close()
	s.Close()

	if On() {
		t.Fatal("On after Close")
	}

	if tok := Open(ctx, DB, "SELECT 1", "", nil); tok.Valid() {
		t.Fatal("Open recorded with no tracer running")
	}

	if _, _, ok := IDs(ctx); ok {
		t.Fatal("IDs found a trace with no tracer running")
	}

	if c, r := s.Start(t.Context(), Request, "", ""); r != nil || c != t.Context() {
		t.Fatal("Start after Close started a trace")
	}
}

// TestSpans checks a span's slot, its parent, its children through With,
// and the ids IDs and Traceparent give.
func TestSpans(t *testing.T) {
	_, ctx, r := started(t)

	// A root context has the root span's id.
	id, sp, ok := IDs(ctx)
	if !ok || id != r.TraceID || sp != r.SpanID(-1) {
		t.Fatalf("IDs = %x %x %v, want %x %x", id, sp, ok, r.TraceID, r.SpanID(-1))
	}

	// An app span and its child.
	tok := Open(ctx, App, "outer", "", []any{"k", 1})
	child := With(ctx, tok)
	inner := Open(child, DB, "SELECT 1", "sqlite", nil)
	inner.Close(0, Failed)
	tok.Close(0, OK)

	slots := r.Slots()
	if len(slots) != 2 || slots[0].Parent != -1 || slots[1].Parent != 0 || !slots[1].Done || slots[1].Code != Failed {
		t.Fatalf("slots = %+v", slots)
	}

	if _, sp, _ := IDs(child); sp != r.SpanID(0) {
		t.Fatalf("child span id = %x, want %x", sp, r.SpanID(0))
	}

	// The traceparent names the span.
	p, st := inner.Traceparent()
	want := fmt.Sprintf("00-%x-%x-01", r.TraceID, r.SpanID(1))
	if p != want || st != "" {
		t.Fatalf("Traceparent = %q %q, want %q", p, st, want)
	}

	if len(r.TraceHex()) != 32 {
		t.Fatalf("TraceHex = %q", r.TraceHex())
	}
}

// TestZeroToken checks that a token outside a trace does nothing.
func TestZeroToken(t *testing.T) {
	started(t)
	ctx := t.Context()
	tok := Open(ctx, DB, "SELECT 1", "", nil)
	tok.Close(0, OK)
	if tok.Valid() || With(ctx, tok) != ctx {
		t.Fatal("zero token recorded")
	}

	if p, s := tok.Traceparent(); p != "" || s != "" {
		t.Fatalf("Traceparent = %q %q", p, s)
	}

	// An untraced context records nothing either.
	if Open(Untraced(ctx), DB, "SELECT 1", "", nil).Valid() {
		t.Fatal("untraced context recorded")
	}

	if _, _, ok := IDs(Untraced(ctx)); ok {
		t.Fatal("untraced context has ids")
	}
}

// TestCap checks that spans past Cap are counted, not kept.
func TestCap(t *testing.T) {
	_, ctx, r := started(t)
	for range Cap + 3 {
		Open(ctx, Cache, "get", "s", nil).Close(1, OK)
	}

	if len(r.Slots()) != Cap || r.Over() != 3 {
		t.Fatalf("slots %d, over %d", len(r.Slots()), r.Over())
	}
}

// TestLate checks that writes after the seal and into a reused recorder
// are dropped and counted.
func TestLate(t *testing.T) {
	s, ctx, r := started(t)
	tok := Open(ctx, HTTP, "GET", "example.com", nil)

	// Seal it: a new span and the open one's end are late.
	before := Late.Load()
	s.Finish(r, 200, OK)
	Open(ctx, DB, "SELECT 1", "", nil)
	tok.Close(200, OK)
	if Late.Load()-before != 2 {
		t.Fatalf("late = %d, want 2", Late.Load()-before)
	}

	if r.Slots()[0].Done {
		t.Fatal("a late end was written")
	}

	// Reuse it: a write with the old generation is refused.
	got := <-s.Queue
	Release(got)
	Open(ctx, DB, "SELECT 1", "", nil)
	if Late.Load()-before != 3 {
		t.Fatalf("late = %d, want 3", Late.Load()-before)
	}
}

// TestFull checks that Finish drops a trace when the queue is full.
func TestFull(t *testing.T) {
	s := NewSink(1)
	t.Cleanup(s.Close)
	for range 2 {
		_, r := s.Start(t.Context(), Command, "", "")
		s.Finish(r, 0, OK)
	}

	if s.Dropped.Load() != 1 {
		t.Fatalf("dropped = %d, want 1", s.Dropped.Load())
	}
}

// TestDrain checks that Drain and Release wait for a writer in flight.
func TestDrain(t *testing.T) {
	_, _, r := started(t)
	r.state.Add(1)

	var wg sync.WaitGroup
	wg.Go(func() {
		time.Sleep(10 * time.Millisecond)
		r.leave()
	})

	Release(r)
	wg.Wait()
	if r.state.Load()&writersMask != 0 {
		t.Fatal("writers left after Release")
	}
}

// TestParent checks that Start continues a valid traceparent with its
// tracestate, and starts a new trace for a bad one.
func TestParent(t *testing.T) {
	s, _, _ := started(t)

	// A valid one is continued.
	long := string(make([]byte, maxState+1))
	ctx, r := s.Start(t.Context(), Request, parent, "k=v")
	if r.TraceHex() != parentID || r.Remote != [8]byte{0xb7, 0xad, 0x6b, 0x71, 0x69, 0x20, 0x33, 0x31} || r.State != "k=v" {
		t.Fatalf("recorder = %x %x %q", r.TraceID, r.Remote, r.State)
	}

	if _, st := Open(ctx, HTTP, "GET", "h", nil).Traceparent(); st != "k=v" {
		t.Fatalf("tracestate = %q", st)
	}

	if _, r := s.Start(t.Context(), Request, parent, long); r.State != "" {
		t.Fatal("kept an oversized tracestate")
	}

	// A tracestate must be a W3C list; a bad one is dropped, the trace
	// kept.
	for v, good := range map[string]bool{
		"k=v":                                 true,
		"a=1, b-2_*/=x , ,c=y":                true,
		"9t@sys=v":                            true,
		"t@s=v,c@d=e":                         true,
		" ":                                   true,
		"k=v\r\nX: y":                         false,
		"k=v w ":                              true,
		"k=":                                  false,
		"k":                                   false,
		"K=v":                                 false,
		"kA=v":                                false,
		"9k=v":                                false,
		"t@9s=v":                              false,
		"@s=v":                                false,
		"k=a=b":                               false,
		"k=a\x7f":                             false,
		"t@" + strings.Repeat("s", 15) + "=v": false,
		strings.Repeat("a", 242) + "@s=v":     false,
		strings.Repeat("k", 257) + "=v":       false,
		"k=" + strings.Repeat("v", 257):       false,
		strings.Repeat("k=v,", 33):            false,
	} {
		if _, r := s.Start(t.Context(), Request, parent, v); r.TraceHex() != parentID || (r.State == v) != good {
			t.Errorf("tracestate %q kept %v, want %v", v, r.State == v, good)
		}
	}

	// A bad one is not.
	bad := []string{
		"",
		"01-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01x",
		"00-0AF7651916CD43DD8448EB211C80319C-b7ad6b7169203331-01",
		"00-00000000000000000000000000000000-b7ad6b7169203331-01",
		"00-0af7651916cd43dd8448eb211c80319c-0000000000000000-01",
		"00-0af7651916cd43dd8448eb211c8031zz-b7ad6b7169203331-01",
		"00-0af7651916cd43dd8448eb211c80319c-b7ad6b71692033zz-01",
		"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-zz",
		"00-0af7651916cd43dd8448eb211c80319c_b7ad6b7169203331-01",
	}
	for _, v := range bad {
		if _, r := s.Start(t.Context(), Request, v, "k=v"); r.TraceHex() == parentID || r.Remote != [8]byte{} || r.State != "" {
			t.Errorf("Start continued %q", v)
		}
	}
}

// TestNodeValue checks that a node answers other keys from its parent.
func TestNodeValue(t *testing.T) {
	type other struct{}
	_, ctx, _ := started(t)
	ctx = context.WithValue(ctx, other{}, 1)
	ctx, _ = (&Sink{Queue: make(chan *Recorder, 1)}).Start(ctx, Request, "", "")
	if ctx.Value(other{}) != 1 {
		t.Fatal("node lost a parent value")
	}
}

// TestConcurrent checks that spans from many goroutines each get a slot.
func TestConcurrent(t *testing.T) {
	s, ctx, r := started(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 10 {
				Open(ctx, Cache, "get", "s", nil).Close(0, OK)
			}
		})
	}

	wg.Wait()
	s.Finish(r, 200, OK)
	got := <-s.Queue
	got.Drain()
	if len(got.Slots()) != 80 {
		t.Fatalf("slots = %d, want 80", len(got.Slots()))
	}
}

// TestCloseArgs checks that Close adds its args after the open ones, in a
// new slice, and that a Close with none keeps them.
func TestCloseArgs(t *testing.T) {
	_, ctx, r := started(t)

	open := make([]any, 2, 8)
	open[0], open[1] = "k", 1
	tok := Open(ctx, Model, "chat m", "", open)
	tok.Close(0, OK, "tokens", 5)
	plain := Open(ctx, Tool, "execute_tool t", "", []any{"a", 2})
	plain.Close(0, OK)
	Token{}.Close(0, OK, "x", 1)

	slots := r.Slots()
	if fmt.Sprint(slots[0].Args) != "[k 1 tokens 5]" || fmt.Sprint(slots[1].Args) != "[a 2]" {
		t.Fatalf("args = %v, %v", slots[0].Args, slots[1].Args)
	}

	// The caller's slice was not written past its length.
	if open[:3][2] != nil {
		t.Fatal("Close wrote into the caller's slice")
	}
}

// TestParentOf checks the traceparent a new root takes from ctx: none
// outside a trace, the root's own span, or the current span.
func TestParentOf(t *testing.T) {
	s, ctx, r := started(t)

	if p, st := Parent(t.Context()); p != "" || st != "" {
		t.Fatalf("untraced = %q %q", p, st)
	}

	if p, _ := Parent(ctx); p != fmt.Sprintf("00-%x-%x-01", r.TraceID, r.SpanID(-1)) {
		t.Fatalf("root = %q", p)
	}

	tok := Open(ctx, Agent, "invoke_agent a", "", nil)
	child := With(ctx, tok)
	if p, _ := Parent(child); p != fmt.Sprintf("00-%x-%x-01", r.TraceID, r.SpanID(0)) {
		t.Fatalf("child = %q", p)
	}

	// It still names the root after the root ended.
	tok.Close(0, OK)
	s.Finish(r, 200, OK)
	if p, _ := Parent(ctx); p != fmt.Sprintf("00-%x-%x-01", r.TraceID, r.SpanID(-1)) {
		t.Fatalf("after finish = %q", p)
	}
}

// TestAttrCap checks that a span keeps at most 128 attributes, counting a
// key-value pair or an Attr as one, at its start and at its end.
func TestAttrCap(t *testing.T) {
	_, ctx, r := started(t)

	// 200 pairs at the start keep 128.
	many := make([]any, 0, 400)
	for i := range 200 {
		many = append(many, fmt.Sprint("k", i), i)
	}

	Open(ctx, App, "many", "", many).Close(0, OK, "late", 1)

	// 127 at the start, a mix, leave room for one at the end.
	mixed := []any{slog.Int("a", 1)}
	for i := range 126 {
		mixed = append(mixed, fmt.Sprint("k", i), i)
	}

	Open(ctx, App, "mixed", "", mixed).Close(0, OK, "tokens", 5, slog.Int("more", 6))

	slots := r.Slots()
	if len(slots[0].Args) != 256 || slots[0].Args[254] != "k127" {
		t.Fatalf("start kept %d args", len(slots[0].Args))
	}

	if got := slots[1].Args; len(got) != 255 || got[253] != "tokens" || got[254] != 5 {
		t.Fatalf("end kept %d args, last %v", len(got), got[len(got)-1])
	}
}

// TestPathCut checks that a request's path is cut to 2048 bytes at a UTF-8
// boundary when its root ends, in a copy, so the queue holds no long path.
func TestPathCut(t *testing.T) {
	s, _, r := started(t)

	long := "/a" + strings.Repeat("é", 2000)
	r.Path = long
	s.Finish(r, 200, OK)

	got := <-s.Queue
	if len(got.Path) > 2048 || !strings.HasSuffix(got.Path, "...") || !utf8.ValidString(got.Path) || !strings.HasPrefix(long, strings.TrimSuffix(got.Path, "...")) {
		t.Fatalf("path cut to %d bytes", len(got.Path))
	}

	if unsafe.StringData(got.Path) == unsafe.StringData(long) {
		t.Fatal("cut path still points at the long one")
	}

	// A path of bytes that start no rune is cut, stepping back no further
	// than a rune's length.
	_, r3 := s.Start(t.Context(), Request, "", "")
	r3.Path = strings.Repeat("\x80", 3000)
	s.Finish(r3, 200, OK)
	if got := <-s.Queue; len(got.Path) != 2048-3 {
		t.Fatalf("invalid path cut to %d bytes", len(got.Path))
	}

	// A short path is kept as it is.
	_, r2 := s.Start(t.Context(), Request, "", "")
	r2.Path = "/users/7"
	s.Finish(r2, 200, OK)
	if got := <-s.Queue; got.Path != "/users/7" {
		t.Fatalf("short path = %q", got.Path)
	}
}
