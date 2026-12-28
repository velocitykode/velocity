// Package span records the spans of one request or command into a fixed
// recorder, for package trace to build and send after the work has ended.
// The framework packages call it; an app uses package trace.
//
// While no tracer runs, each call costs one atomic load. While one runs, a
// span takes a slot of its recorder through an atomic index, and reads the
// clock at its start and at its end. A write after the seal, or into a
// recorder that has been reused, is dropped and counted.
package span

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Cap is the most spans one recorder keeps; the rest are counted.
const Cap = 256

// maxState is the longest tracestate value kept (W3C Trace Context, 3.3.1.1).
const maxState = 512

// maxAttrs is the most attributes a span keeps; the rest are dropped.
const maxAttrs = 128

// maxPath is the longest request path a root keeps, ... included.
const maxPath = 2048

// Kind is what a span or a recorder's root is.
type Kind uint8

// The kinds of spans.
const (
	// Request is the root of a request.
	Request Kind = iota + 1
	// Command is the root of a command.
	Command
	// DB is one SQL statement.
	DB
	// Cache is one cache call.
	Cache
	// HTTP is one outgoing HTTP call.
	HTTP
	// Page is one page render.
	Page
	// App is a span the app opened.
	App
	// Job is the root of one try of a job.
	Job
	// Push is one job pushed.
	Push
	// Mail is one mail sent.
	Mail
	// Publish is one event published to a channel of streams.
	Publish
	// Message is the root of one message a WebSocket client sent.
	Message
	// Agent is one AI run: a prompt or an agent, every step and tool in it.
	Agent
	// Model is one call to an AI model: a step's answer or an embedding.
	Model
	// Tool is one tool the model asked for, run by the app.
	Tool
	// Run is the root of work that goes on after its request's root ended,
	// such as an AI run streamed to the client; it continues that trace.
	Run
	// MCP is one MCP request served: the root of a stdio request, or a
	// child of the HTTP request's root.
	MCP
	// MCPCall is one request an MCP client sends.
	MCPCall
)

// Code is how a span or a root ended.
type Code uint8

// The codes a span can end with.
const (
	// OK is a span that ended without an error.
	OK Code = iota
	// Failed is a span that ended with an error.
	Failed
	// Timeout is a span whose deadline passed.
	Timeout
	// Canceled is a span whose context was canceled.
	Canceled
	// Panic is a root whose work panicked.
	Panic
)

// String returns the code's name, such as timeout.
func (c Code) String() string {
	switch c {
	case OK:
		return "ok"
	case Timeout:
		return "timeout"
	case Canceled:
		return "canceled"
	case Panic:
		return "panic"
	}

	return "error"
}

// CodeOf returns the code for err: OK for nil, Timeout or Canceled for a
// context end, else Failed.
func CodeOf(err error) Code {
	switch {
	case err == nil:
		return OK
	case errors.Is(err, context.DeadlineExceeded):
		return Timeout
	case errors.Is(err, context.Canceled):
		return Canceled
	}

	return Failed
}

// Slot is one span. Its texts point at the caller's strings; nothing is
// copied.
type Slot struct {
	// Start and End are nanoseconds since the recorder's Base.
	Start, End int64
	// Parent is the slot of the parent span, or -1 for the root.
	Parent int32
	// Status is an HTTP status, or 1 for a cache hit.
	Status int32
	// Kind is what the span is.
	Kind Kind
	// Code is how it ended.
	Code Code
	// Done is true once the span ended before the seal.
	Done bool
	// Name is the SQL, the cache call, the method, the component or the
	// app's name.
	Name string
	// Detail is the engine, the cache space or the host.
	Detail string
	// Args are key-value pairs: the app's, or an AI span's, set at its
	// start and added to at its end.
	Args []any
}

// state bits: the generation sits above bit 32, then the sealed flag, then
// the count of writers in flight.
const (
	sealedBit   = 1 << 31
	writersMask = sealedBit - 1
)

// Recorder holds the spans of one request or command.
type Recorder struct {
	// state is the generation, the sealed flag and the writers in flight.
	state atomic.Uint64
	// next is the index of the next free slot.
	next atomic.Int32
	// over counts the spans past Cap.
	over atomic.Int32
	// Kind is Request, Command, Job or Message.
	Kind Kind
	// TraceID is the trace's id.
	TraceID [16]byte
	// Remote is the parent span id from traceparent, or zero.
	Remote [8]byte
	// Seed is the root span id; a slot's id is Seed XOR its number.
	Seed uint64
	// State is the tracestate passed on, or "".
	State string
	// Base is when the root started.
	Base time.Time
	// End is when the root ended, in nanoseconds since Base.
	End int64
	// Name is the command's or the job's name, or the message's event.
	Name string
	// Channel is the message's channel.
	Channel string
	// JobID and Attempt are the job's id and try.
	JobID   int64
	Attempt int
	// Method, Path and Pattern are the request's method, path and route.
	Method, Path, Pattern string
	// RequestID is the request's id, or an MCP request's JSON-RPC id.
	RequestID string
	// Version is an MCP request's protocol version.
	Version string
	// Status is the response status.
	Status int
	// Code is how the root ended.
	Code Code
	// slots are the spans.
	slots [Cap]Slot
}

// gen returns the recorder's generation.
func (r *Recorder) gen() uint32 { return uint32(r.state.Load() >> 32) }

// enter adds a writer when the recorder is in generation gen and not sealed.
func (r *Recorder) enter(gen uint32) bool {
	s := r.state.Add(1)
	if uint32(s>>32) != gen || s&sealedBit != 0 {
		r.leave()
		return false
	}

	return true
}

// leave removes a writer.
func (r *Recorder) leave() { r.state.Add(^uint64(0)) }

// Drain waits until the writers that entered before the seal have left.
// Each one writes a few fields, so the wait is short.
func (r *Recorder) Drain() {
	for r.state.Load()&writersMask != 0 {
		runtime.Gosched()
	}
}

// Slots returns the spans recorded, after Drain.
func (r *Recorder) Slots() []Slot { return r.slots[:min(int(r.next.Load()), Cap)] }

// Over returns the number of spans past Cap.
func (r *Recorder) Over() int { return int(r.over.Load()) }

// TraceHex returns the trace id as 32 hex digits.
func (r *Recorder) TraceHex() string { return hex.EncodeToString(r.TraceID[:]) }

// SpanID returns the id of slot i, or of the root for -1.
func (r *Recorder) SpanID(i int32) [8]byte { return spanID(r.Seed, i) }

// spanID returns seed XOR (i+1) as 8 bytes.
func spanID(seed uint64, i int32) [8]byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], seed^uint64(i+1))

	return b
}

// Late counts the writes dropped after a seal or into a reused recorder.
var Late atomic.Int64

// live counts the running tracers; 0 makes every call return at once.
var live atomic.Int32

// On reports whether a tracer runs.
func On() bool { return live.Load() != 0 }

// pool keeps the recorders between requests.
var pool = sync.Pool{New: func() any { return new(Recorder) }}

// Sink takes the sealed recorders of one tracer.
type Sink struct {
	// Queue carries each sealed recorder to the tracer's goroutine.
	Queue chan *Recorder
	// Dropped counts the recorders the full queue refused.
	Dropped atomic.Int64
	// closed is set once the tracer stops; Start traces nothing then.
	closed atomic.Bool
}

// NewSink returns a sink whose queue holds size recorders, and counts it as
// a running tracer until Close.
func NewSink(size int) *Sink {
	live.Add(1)

	return &Sink{Queue: make(chan *Recorder, size)}
}

// Close stops the sink taking new work, once.
func (s *Sink) Close() {
	if s.closed.CompareAndSwap(false, true) {
		live.Add(-1)
	}
}

// Start returns ctx with a new recorder of kind, and the recorder. It
// continues the trace traceparent names when valid, with tracestate. After
// Close it returns ctx and nil.
func (s *Sink) Start(ctx context.Context, kind Kind, traceparent, tracestate string) (context.Context, *Recorder) {
	if s.closed.Load() {
		return ctx, nil
	}

	// Take a recorder; its generation was moved on when it was put back.
	r := pool.Get().(*Recorder)
	r.next.Store(0)
	r.over.Store(0)
	r.Kind, r.Remote, r.State, r.Name, r.Channel, r.Method, r.Path, r.Pattern, r.RequestID, r.Version = kind, [8]byte{}, "", "", "", "", "", "", "", ""
	r.Status, r.Code, r.End, r.JobID, r.Attempt = 0, OK, 0, 0, 0
	r.Base = time.Now()

	// Continue the caller's trace, or start one, and seed the span ids.
	var b [24]byte
	rand.Read(b[:])
	if id, parent, ok := parseParent(traceparent); ok {
		r.TraceID, r.Remote = id, parent
		if len(tracestate) <= maxState && validState(tracestate) {
			r.State = tracestate
		}
	} else {
		copy(r.TraceID[:], b[:16])
	}

	r.Seed = binary.BigEndian.Uint64(b[16:]) | 1<<63

	return &node{Context: ctx, rec: r, gen: r.gen(), trace: r.TraceID, seed: r.Seed, state: r.State, slot: -1}, r
}

// Finish ends r's root with status and code, seals it and hands it to the
// tracer without waiting: a full queue drops it and counts it.
func (s *Sink) Finish(r *Recorder, status int, code Code) {
	r.End = int64(time.Since(r.Base))
	r.Status, r.Code = status, code

	// Cut a long path now, at a UTF-8 boundary and in a copy, so the queue
	// holds no long path.
	if len(r.Path) > maxPath {
		n := maxPath - len("...")
		for range utf8.UTFMax - 1 {
			if utf8.RuneStart(r.Path[n]) {
				break
			}

			n--
		}

		r.Path = r.Path[:n] + "..."
	}

	r.state.Or(sealedBit)

	select {
	case s.Queue <- r:
	default:
		s.Dropped.Add(1)
		Release(r)
	}
}

// Release waits for r's writers, moves its generation on, so a late writer
// cannot reach the next owner, and puts it back in the pool.
func Release(r *Recorder) {
	r.Drain()
	for {
		old := r.state.Load()
		next := (old>>32+1)<<32 | old&writersMask
		if r.state.CompareAndSwap(old, next) {
			break
		}
	}

	pool.Put(r)
}

// parseParent returns the trace id and parent id of a version 00
// traceparent, such as 00-<32 hex>-<16 hex>-01 (W3C Trace Context, 3.2).
// validState reports whether v is a W3C tracestate list: at most 32
// members, separated by commas with optional spaces and tabs, each
// key=value with a key of lower-case letters, digits and _-*/, starting
// with a letter, or tenant@system with a tenant that may start with a
// digit, and a value of 1 to
// 256 printable ASCII characters but comma and =; spaces around a member
// are not part of it.
// Empty members are allowed. A CR, LF or control character never passes.
func validState(v string) bool {
	n := 0
	for m := range strings.SplitSeq(v, ",") {
		m = strings.Trim(m, " \t")
		if m == "" {
			continue
		}

		key, val, ok := strings.Cut(m, "=")
		if n++; n > 32 || !ok || !validKey(key) || val == "" || len(val) > 256 {
			return false
		}

		for i := range len(val) {
			if c := val[i]; c < 0x20 || c > 0x7e || c == ',' || c == '=' {
				return false
			}
		}
	}

	return true
}

// validKey reports whether k is a tracestate key: simple-key, or
// tenant@system with a tenant of at most 241 and a system of at most 14
// characters.
func validKey(k string) bool {
	tenant, system, multi := strings.Cut(k, "@")
	if !multi {
		return len(k) <= 256 && keyPart(k, true)
	}

	return len(tenant) <= 241 && len(system) <= 14 && keyPart(tenant, false) && keyPart(system, true)
}

// keyPart reports whether p is one or more of a-z, 0-9, _, -, * and /,
// starting with a lower-case letter, or also a digit when letterFirst is
// false, as a tenant may.
func keyPart(p string, letterFirst bool) bool {
	if p == "" {
		return false
	}

	for i := range len(p) {
		c := p[i]
		lower, digit := c >= 'a' && c <= 'z', c >= '0' && c <= '9'
		switch {
		case i == 0 && !lower && !(digit && !letterFirst):
			return false
		case !lower && !digit && c != '_' && c != '-' && c != '*' && c != '/':
			return false
		}
	}

	return true
}

func parseParent(v string) (id [16]byte, parent [8]byte, ok bool) {
	if len(v) != 55 || v[0:3] != "00-" || v[35] != '-' || v[52] != '-' {
		return id, parent, false
	}

	_, e1 := hex.Decode(id[:], []byte(v[3:35]))
	_, e2 := hex.Decode(parent[:], []byte(v[36:52]))
	var flags [1]byte
	_, e3 := hex.Decode(flags[:], []byte(v[53:55]))
	if e1 != nil || e2 != nil || e3 != nil || id == [16]byte{} || parent == [8]byte{} || lower(v) {
		return id, parent, false
	}

	return id, parent, true
}

// lower reports whether v holds an upper-case hex digit, which W3C refuses.
func lower(v string) bool {
	for i := range len(v) {
		if 'A' <= v[i] && v[i] <= 'F' {
			return true
		}
	}

	return false
}

// key is the context key of a node.
type key struct{}

// node is a context inside a trace: the recorder, its generation, the ids
// and the current span. An untraced node has no recorder.
type node struct {
	context.Context
	// rec is the recorder, or nil for an untraced context.
	rec *Recorder
	// gen is the generation rec had when the trace started.
	gen uint32
	// trace and seed are copies of the ids, safe to read after rec is
	// reused.
	trace [16]byte
	seed  uint64
	// state is the tracestate passed on.
	state string
	// slot is the current span, or -1 for the root.
	slot int32
}

// Value returns the node for key, else asks the parent.
func (n *node) Value(k any) any {
	if k == (key{}) {
		return n
	}

	return n.Context.Value(k)
}

// lookup returns the traced node of ctx, or nil.
func lookup(ctx context.Context) *node {
	if live.Load() == 0 {
		return nil
	}

	n, _ := ctx.Value(key{}).(*node)
	if n == nil || n.rec == nil {
		return nil
	}

	return n
}

// Untraced returns ctx in which no span is recorded.
func Untraced(ctx context.Context) context.Context { return &node{Context: ctx, slot: -1} }

// IDs returns the trace id and current span id of ctx, and whether it is
// traced.
func IDs(ctx context.Context) (trace [16]byte, span [8]byte, ok bool) {
	n := lookup(ctx)
	if n == nil {
		return trace, span, false
	}

	return n.trace, spanID(n.seed, n.slot), true
}

// Parent returns the traceparent and tracestate that name ctx's current
// span as the parent of a new root, or "" when ctx is not traced. It reads
// copies of the ids, so it works after the root ended.
func Parent(ctx context.Context) (parent, state string) {
	n := lookup(ctx)
	if n == nil {
		return "", ""
	}

	return Token{n: n, slot: n.slot}.Traceparent()
}

// Token is an open span; the zero Token records nothing.
type Token struct {
	// n is the node the span was opened in.
	n *node
	// slot is its slot.
	slot int32
}

// Open starts a span of kind in ctx's trace. It records nothing when ctx
// is not traced, the recorder is sealed or full.
func Open(ctx context.Context, kind Kind, name, detail string, args []any) Token {
	n := lookup(ctx)
	if n == nil {
		return Token{}
	}

	// Take a slot while the recorder is still this trace's.
	r := n.rec
	if !r.enter(n.gen) {
		Late.Add(1)
		return Token{}
	}

	i := r.next.Add(1) - 1
	if i >= Cap {
		r.over.Add(1)
		r.leave()

		return Token{}
	}

	end, _ := fit(args, maxAttrs)
	r.slots[i] = Slot{Start: int64(time.Since(r.Base)), Parent: n.slot, Kind: kind, Name: name, Detail: detail, Args: args[:end]}
	r.leave()

	return Token{n: n, slot: i}
}

// Valid reports whether t records.
func (t Token) Valid() bool { return t.n != nil }

// Close ends the span with status and code, and adds args, key-value
// pairs known only at the end, such as the tokens a model used.
func (t Token) Close(status int, code Code, args ...any) {
	if t.n == nil {
		return
	}

	r := t.n.rec
	if !r.enter(t.n.gen) {
		Late.Add(1)
		return
	}

	s := &r.slots[t.slot]
	s.End, s.Status, s.Code, s.Done = int64(time.Since(r.Base)), int32(status), code, true

	// Add the args that fit within maxAttrs.
	_, kept := fit(s.Args, maxAttrs)
	if end, _ := fit(args, maxAttrs-kept); end > 0 {
		s.Args = slices.Concat(s.Args, args[:end])
	}

	r.leave()
}

// fit returns the length of the longest start of args that holds at most
// room attributes, and their count; as for slog, a key and its value, an
// Attr or a lone value counts as one.
func fit(args []any, room int) (end, n int) {
	for end < len(args) && n < room {
		if _, ok := args[end].(string); ok && end+1 < len(args) {
			end += 2
		} else {
			end++
		}

		n++
	}

	return end, n
}

// With returns ctx with t as the current span, so spans opened in it are
// t's children.
func With(ctx context.Context, t Token) context.Context {
	if t.n == nil {
		return ctx
	}

	n := *t.n
	n.Context, n.slot = ctx, t.slot

	return &n
}

// Traceparent returns the traceparent and tracestate that name t as the
// parent of a call it makes.
func (t Token) Traceparent() (parent, state string) {
	if t.n == nil {
		return "", ""
	}

	id := spanID(t.n.seed, t.slot)
	b := make([]byte, 0, 55)
	b = append(b, "00-"...)
	b = hex.AppendEncode(b, t.n.trace[:])
	b = append(b, '-')
	b = hex.AppendEncode(b, id[:])
	b = append(b, "-01"...)

	return string(b), t.n.state
}

// SinkOf returns the sink of a *trace.Tracer, or nil for a nil one. Package
// trace sets it in init; it takes any because trace imports this package.
var SinkOf func(t any) *Sink
