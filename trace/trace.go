// Package trace turns each request and command into a trace and sends the
// ones worth keeping to an OTLP/HTTP endpoint, so a failure arrives with its
// call tree: the request, its SQL, cache calls, outgoing HTTP calls and page
// render.
//
// A velocity app turns it on with TraceEndpoint, such as from
// TRACE_ENDPOINT, which takes the traces as binary protobuf, or with its own
// Exporter passed to App.Trace; with neither, tracing is off, and then each
// would-be span costs one atomic load:
//
//	TRACE_ENDPOINT=http://collector:4318
//	TRACE_SEND=errors,slow
//
// The work on the request is small: a span takes a slot of a fixed recorder
// and reads the clock twice. A request keeps at most 256 spans; the rest are
// counted on its root span. Once the request ends, one goroutine decides
// whether to send the trace, by Send: errors keeps a 5xx, a panic or a trace
// with a failed SQL statement, HTTP call or app span; slow keeps one longer than Slow;
// all keeps every one. Rate caps the traces sent each second. Only then are
// the spans built, the SQL with its literals replaced by ?, never a bound
// value, and sent in batches.
//
// An app span marks its own work:
//
//	ctx, end := trace.Span(ctx, "billing.charge", "user.id", id)
//	err := charge(ctx, id)
//	end(err)
//
// A request continues the trace of an incoming traceparent header, and a
// command the one the TRACEPARENT and TRACESTATE variables name. The HTTP
// client sends traceparent on. When the client sends no X-Request-Id, the
// request id is the trace id, and every log line written inside a trace
// carries trace_id and span_id.
package trace

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/span"
)

// Config sets where traces go and which ones are sent.
type Config struct {
	// Endpoint is the OTLP/HTTP address, such as http://collector:4318;
	// traces go to its /v1/traces. Empty turns tracing off.
	Endpoint string
	// Headers are sent with each export, such as an auth token.
	Headers map[string]string
	// Send lists the traces sent: errors, slow or all.
	Send []string
	// Slow is the duration above which a trace counts as slow.
	Slow time.Duration
	// Rate is the most traces sent per second; the rest are counted. 0
	// sets no cap.
	Rate int
	// Service names the service in each trace. A velocity app sets it from
	// its Name; empty sends unknown_service:<executable>, as OTel does.
	Service string
}

// DefaultConfig returns tracing off; once Endpoint is set, it sends the
// traces with errors, at most 10 a second, and counts a trace slow above 1s.
func DefaultConfig() Config {
	return Config{Send: []string{"errors"}, Slow: time.Second, Rate: 10}
}

// The internal limits of the tracer's goroutine.
const (
	// queueSize is the most ended traces waiting to be decided: 4096 per
	// drainEvery is 200,000 traces a second.
	queueSize = 4096
	// drainEvery is how often the goroutine takes the ended traces.
	drainEvery = 20 * time.Millisecond
	// batchSpans is the span count that sends a batch at once.
	batchSpans = 512
	// batchWait is the longest a span waits in a batch.
	batchWait = time.Second
	// maxBatches is the most built batches waiting for the export
	// goroutine; a batch past them is dropped and counted as lost.
	maxBatches = 4
	// exportWait bounds one export.
	exportWait = 10 * time.Second
	// closeWait bounds all the sending at Close.
	closeWait = 5 * time.Second
	// closeGrace is how long Close waits past closeWait for an exporter
	// that ignores its context.
	closeGrace = 250 * time.Millisecond
)

// Kind is the role of a span, as OTLP's SpanKind numbers it.
type Kind int

// The kinds of spans.
const (
	// Internal is work inside the app, such as a page render.
	Internal Kind = 1
	// Server is a request the app answers.
	Server Kind = 2
	// Client is a call the app makes, such as SQL or HTTP.
	Client Kind = 3
	// Producer is a job the app pushes.
	Producer Kind = 4
	// Consumer is a try of a job the app runs.
	Consumer Kind = 5
)

// SpanData is one built span, as an Exporter gets it.
type SpanData struct {
	// TraceID and SpanID name the span; Parent is zero for a root.
	TraceID [16]byte
	SpanID  [8]byte
	Parent  [8]byte
	// TraceState is the W3C tracestate of the trace, or "".
	TraceState string
	// Name is the span's name, such as GET /users/{id}.
	Name string
	// Kind is its role.
	Kind Kind
	// Start and End are when it ran.
	Start, End time.Time
	// Attrs describe it.
	Attrs []slog.Attr
	// Failed is true for a span that ended in an error.
	Failed bool
}

// Exporter sends built spans somewhere. The tracer calls Export from one
// goroutine; spans is reused after Export returns. When Export fails, its
// traces are dropped and counted as not sent; only the built-in OTLP
// exporter keeps them to try again.
type Exporter interface {
	// Export sends spans before ctx ends.
	Export(ctx context.Context, spans []SpanData) error
}

// stats are a tracer's counts since New.
type stats struct {
	// Sent is the traces exported.
	Sent int64
	// Limited is the traces Rate kept from being sent.
	Limited int64
	// Dropped is the traces the full queue refused.
	Dropped int64
	// Late is the span writes that came after their trace ended, across
	// all tracers.
	Late int64
	// Failed is the exports that returned an error.
	Failed int64
	// Lost is the traces not sent: refused for good, failed in an app's
	// own exporter, dropped from a full backlog or while the export
	// goroutine was behind, or left when Close's limit ended; a span too
	// big for one OTLP request counts as one too.
	Lost int64
	// err is the last failed export's error.
	err error
}

// ExportError is the error Close returns when traces were not sent: Traces
// counts every one lost since New, and Err is the last failed export's
// error, or context.DeadlineExceeded when none failed.
type ExportError struct {
	// Traces is the traces not sent.
	Traces int64
	// Err is the last failed export's error.
	Err error
}

// Error says how many traces were not sent, and why.
func (e *ExportError) Error() string {
	return fmt.Sprintf("trace: %d traces not sent: %v", e.Traces, e.Err)
}

// Unwrap returns the last failed export's error.
func (e *ExportError) Unwrap() error { return e.Err }

// Tracer decides and sends the traces of the requests and commands it
// starts. Many goroutines can use one at once.
type Tracer struct {
	// sink takes the ended recorders.
	sink *span.Sink
	// cfg is the settings.
	cfg Config
	// exp sends the batches.
	exp Exporter
	// stop ends the goroutines; done is closed when both have ended.
	stop, done chan struct{}
	// once closes once.
	once sync.Once
	// mu guards totals.
	mu sync.Mutex
	// totals are the counts.
	totals stats
	// ctx bounds every export; Close cancels it at its limit.
	ctx    context.Context
	cancel context.CancelFunc
	// holds is true for the built-in exporter: a failed batch waits in the
	// backlog. An app's own exporter loses it.
	holds bool
}

// New returns a tracer that sends to exp, or with exp nil to cfg.Endpoint
// over OTLP/HTTP, and starts its goroutine. With exp nil and no Endpoint it
// returns nil: tracing is off. It fails when cfg has a value it cannot use.
func New(cfg Config, exp Exporter) (*Tracer, error) {
	// Check every setting, then turn tracing off without an endpoint.
	if err := check(cfg); err != nil {
		return nil, err
	}

	if exp == nil && cfg.Endpoint == "" {
		return nil, nil
	}

	// Send to the endpoint unless the app has its own exporter.
	if exp == nil {
		return start(cfg, newOTLP(cfg), true), nil
	}

	return start(cfg, exp, false), nil
}

// start returns a tracer that sends to exp, keeping failed batches to try
// again when holds is set, and starts its goroutine.
func start(cfg Config, exp Exporter, holds bool) *Tracer {
	t := &Tracer{sink: span.NewSink(queueSize), cfg: cfg, exp: exp, stop: make(chan struct{}), done: make(chan struct{}), holds: holds}
	t.ctx, t.cancel = context.WithCancel(context.Background())
	go t.run()

	return t
}

// shown returns the endpoint u as an error may print it: its scheme, host
// and path, never its user info or query, which may hold credentials; one
// that did not parse is not printed.
func shown(u *url.URL, err error) any {
	if err != nil {
		return config.Secret{}
	}

	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// loopback reports whether host is this machine: localhost or a loopback
// address.
func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	a, err := netip.ParseAddr(host)

	return err == nil && a.IsLoopback()
}

// check returns a SettingError for each value of cfg it cannot use.
func check(cfg Config) error {
	var errs []error
	if cfg.Endpoint != "" {
		u, err := url.Parse(cfg.Endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, config.Invalid("trace", "Endpoint", shown(u, err), "is not an http or https address such as http://collector:4318"))
		}
	}

	// Headers often carry a token: refuse them over plain http to a host
	// that is not this machine.
	if u, err := url.Parse(cfg.Endpoint); err == nil && len(cfg.Headers) > 0 && u.Scheme == "http" && !loopback(u.Hostname()) {
		errs = append(errs, config.Invalid("trace", "Headers", config.NewSecret("set"), "need an https Endpoint unless the collector is on this machine"))
	}

	for _, name := range slices.Sorted(maps.Keys(cfg.Headers)) {
		switch {
		case !token(name):
			errs = append(errs, config.Invalid("trace", "Headers", config.NewSecret(name), "has a key that is not a header name"))
		case strings.ContainsAny(cfg.Headers[name], "\r\n\x00"):
			errs = append(errs, config.Invalid("trace", "Headers["+name+"]", config.NewSecret(cfg.Headers[name]), "holds a line break or NUL"))
		}
	}

	if len(cfg.Send) == 0 {
		errs = append(errs, config.Invalid("trace", "Send", cfg.Send, "must be set"))
	}

	for i, s := range cfg.Send {
		field := fmt.Sprintf("Send[%d]", i)
		switch {
		case s != "errors" && s != "slow" && s != "all":
			errs = append(errs, config.Invalid("trace", field, s, "is not errors, slow or all"))
		case slices.Contains(cfg.Send[:i], s):
			errs = append(errs, config.Invalid("trace", field, s, "is listed twice"))
		}
	}

	if cfg.Slow <= 0 {
		errs = append(errs, config.Invalid("trace", "Slow", cfg.Slow, "must be above zero"))
	}

	if cfg.Rate < 0 {
		errs = append(errs, config.Invalid("trace", "Rate", cfg.Rate, "must not be below zero"))
	}

	return errors.Join(errs...)
}

// token reports whether s is an HTTP field name (RFC 9110, 5.1).
func token(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}

	return true
}

// Close stops taking traces and sends what waits: an export in flight, the
// backlog and the queue, within 5s in all; an export still running then is
// cut. It returns an *ExportError counting the traces never sent, else
// nil. A later Close returns nil; so does Close on nil.
func (t *Tracer) Close() error {
	if t == nil {
		return nil
	}

	var err error
	t.once.Do(func() {
		// Stop the goroutine; at the limit, cut its export. An exporter
		// that ignores its context cannot hold Close past closeGrace more.
		t.sink.Close()
		close(t.stop)
		cut := time.AfterFunc(closeWait, t.cancel)
		select {
		case <-t.done:
		case <-time.After(closeWait + closeGrace):
		}

		cut.Stop()
		t.cancel()

		if s := t.counts(); s.Lost > 0 {
			err = &ExportError{Traces: s.Lost, Err: cmp.Or(s.err, context.DeadlineExceeded)}
		}
	})

	return err
}

// counts returns the tracer's counts.
func (t *Tracer) counts() stats {
	t.mu.Lock()
	s := t.totals
	t.mu.Unlock()

	s.Dropped = t.sink.Dropped.Load()
	s.Late = span.Late.Load()

	return s
}

// count adds to the counts under the lock.
func (t *Tracer) count(f func(s *stats)) {
	t.mu.Lock()
	f(&t.totals)
	t.mu.Unlock()
}

// Span starts a span named name in ctx's trace, with key-value pairs as for
// slog, and returns the context its own spans go under and the func that
// ends it. A non-nil error to end marks the span failed, by its kind only,
// such as error or timeout, never its message. Outside a trace it records
// nothing.
func Span(ctx context.Context, name string, args ...any) (context.Context, func(err error)) {
	op := probe.Start(ctx, probe.App, name, "", args)
	if !op.Valid() {
		return ctx, func(error) {}
	}

	return op.Inside(ctx), func(err error) { op.End(0, err) }
}

// Untraced returns ctx in which the framework records no spans, for work
// that is not the request's, such as a cleanup goroutine started from it.
func Untraced(ctx context.Context) context.Context { return probe.Untraced(ctx) }

// init lets packages web and velocity reach a tracer's sink, which start
// and end the traces.
func init() {
	span.SinkOf = func(t any) *span.Sink {
		if tr, _ := t.(*Tracer); tr != nil {
			return tr.sink
		}

		return nil
	}
}
