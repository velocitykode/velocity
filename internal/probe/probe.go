// Package probe is the framework's one emitter. Each place that does work
// worth watching reports it here: a request, a command, an SQL statement, a
// cache call, an outgoing HTTP call, a page render, an event published and an
// app span. Readers take what it reports; the trace recorder is one.
//
// While no reader runs, each call costs one atomic load.
package probe

import (
	"context"

	"go.vel.build/velocity/internal/span"
)

// Kind is what a piece of work is.
type Kind = span.Kind

// The kinds of work.
const (
	// Request is a request the app answers.
	Request = span.Request
	// Command is a command the app runs.
	Command = span.Command
	// DB is one SQL statement.
	DB = span.DB
	// Cache is one cache call.
	Cache = span.Cache
	// HTTP is one outgoing HTTP call.
	HTTP = span.HTTP
	// Page is one page render.
	Page = span.Page
	// App is a span the app opened.
	App = span.App
	// Job is one try of a job.
	Job = span.Job
	// Push is one job pushed.
	Push = span.Push
	// Mail is one mail sent.
	Mail = span.Mail
	// Publish is one event published to a channel of streams.
	Publish = span.Publish
	// Message is the root of one message a WebSocket client sent.
	Message = span.Message
	// Agent is one AI run.
	Agent = span.Agent
	// Model is one call to an AI model.
	Model = span.Model
	// Tool is one tool run for a model.
	Tool = span.Tool
	// Run is the root of work that outlives its request's root.
	Run = span.Run
	// MCP is one MCP request served.
	MCP = span.MCP
	// MCPCall is one request an MCP client sends.
	MCPCall = span.MCPCall
)

// Code is how a piece of work ended.
type Code = span.Code

// Panic is the code of work that panicked.
const Panic = span.Panic

// CodeOf returns the code of err: ok, timeout, canceled or failed.
func CodeOf(err error) Code { return span.CodeOf(err) }

// ErrorKind names how err failed, for an event: error, timeout or
// canceled, never its message; "" for nil.
func ErrorKind(err error) string {
	if err == nil {
		return ""
	}

	return span.CodeOf(err).String()
}

// On reports whether a reader runs.
func On() bool { return span.On() }

// Op is one piece of work in progress; the zero Op reports nothing.
type Op struct {
	// tok is its span.
	tok span.Token
}

// Start reports the start of work of kind in ctx: name is the SQL, the
// cache call, the method, the component or the app's name, and detail the
// engine, the cache space or the host. args are an app span's pairs.
func Start(ctx context.Context, kind Kind, name, detail string, args []any) Op {
	return Op{tok: span.Open(ctx, kind, name, detail, args)}
}

// End reports the end of the work: status is an HTTP status, or 1 for a
// cache hit, err its error, and args key-value pairs known at the end.
func (o Op) End(status int, err error, args ...any) {
	o.tok.Close(status, span.CodeOf(err), args...)
}

// Valid reports whether o reports.
func (o Op) Valid() bool { return o.tok.Valid() }

// Inside returns ctx with o as the current work, so work started in it is
// o's child.
func (o Op) Inside(ctx context.Context) context.Context { return span.With(ctx, o.tok) }

// Traceparent returns the traceparent and tracestate that name o as the
// parent of a call it makes.
func (o Op) Traceparent() (parent, state string) { return o.tok.Traceparent() }

// Source starts the roots of one tracer; nil starts none.
type Source = span.Sink

// SourceOf returns the source of a *trace.Tracer, or nil for a nil one.
func SourceOf(t any) *Source { return span.SinkOf(t) }

// AppSource returns the source of a *velocity.App's tracer, or nil when
// tracing is off. Package velocity sets it.
var AppSource func(app any) *Source

// Root is a request, a command or a job's try in progress; the zero Root reports
// nothing.
type Root struct {
	// src takes it once it ends.
	src *Source
	// rec records its work.
	rec *span.Recorder
}

// Begin reports the start of a request, a command or a job's try in ctx, continuing the
// trace traceparent names when valid, and returns the context its work runs
// in. With src nil it reports nothing.
func Begin(ctx context.Context, src *Source, kind Kind, traceparent, tracestate string) (context.Context, Root) {
	if src == nil {
		return ctx, Root{}
	}

	ctx, rec := src.Start(ctx, kind, traceparent, tracestate)

	return ctx, Root{src: src, rec: rec}
}

// Valid reports whether r reports.
func (r Root) Valid() bool { return r.rec != nil }

// TraceID returns the root's trace id as 32 hex digits, "" on the zero
// Root.
func (r Root) TraceID() string {
	if r.rec == nil {
		return ""
	}

	return r.rec.TraceHex()
}

// Request names a request root by its method, path and request id. It does
// nothing on the zero Root.
func (r Root) Request(method, path, id string) {
	if r.rec != nil {
		r.rec.Method, r.rec.Path, r.rec.RequestID = method, path, id
	}
}

// Command names a command root. It does nothing on the zero Root.
func (r Root) Command(name string) {
	if r.rec != nil {
		r.rec.Name = name
	}
}

// MCP names the root of an MCP request served over stdio by its method
// and target, such as tools/call deploy, target "" for none, with its
// JSON-RPC id and protocol version. It does nothing on the zero Root.
func (r Root) MCP(method, target, id, version string) {
	if r.rec == nil {
		return
	}

	r.rec.Name, r.rec.RequestID, r.rec.Version = method, id, version
	if target != "" {
		r.rec.Name += " " + target
	}
}

// Message names a message root by its channel and event. It does nothing
// on the zero Root.
func (r Root) Message(channel, event string) {
	if r.rec != nil {
		r.rec.Channel, r.rec.Name = channel, event
	}
}

// Run names a run root, such as invoke_agent support.
func (r Root) Run(name string) {
	if r.rec != nil {
		r.rec.Name = name
	}
}

// Parent returns the traceparent and tracestate that make ctx's current
// work the parent of a new root, for Begin; "" when ctx is not traced.
func Parent(ctx context.Context) (traceparent, tracestate string) { return span.Parent(ctx) }

// Job names a job root by the job's name, id and try. It does nothing on
// the zero Root.
func (r Root) Job(name string, id int64, attempt int) {
	if r.rec != nil {
		r.rec.Name, r.rec.JobID, r.rec.Attempt = name, id, attempt
	}
}

// End reports the end of the root: the route the mux picked, the status
// sent and how it ended. It does nothing on the zero Root.
func (r Root) End(pattern string, status int, code Code) {
	if r.rec == nil {
		return
	}

	r.rec.Pattern = pattern
	r.src.Finish(r.rec, status, code)
}

// Untraced returns ctx in which nothing is reported.
func Untraced(ctx context.Context) context.Context { return span.Untraced(ctx) }

// IDs returns the trace id and current span id of ctx, and whether it is
// traced.
func IDs(ctx context.Context) (trace [16]byte, id [8]byte, ok bool) { return span.IDs(ctx) }
