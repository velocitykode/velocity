package trace

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.vel.build/velocity/internal/span"
	"go.vel.build/velocity/internal/sqltext"
)

// run takes the ended traces every drainEvery and builds the ones Send
// keeps within Rate into batches, which its export goroutine sends, until
// stop; then it hands over the last batch, waits for the export goroutine
// and ends. A stalled export never stops the draining. It never blocks on
// the queue, so a request's send wakes nothing.
func (t *Tracer) run() {
	defer close(t.done)

	// The goroutine's own state: the batch, the rate's tokens and the
	// cleaned SQL.
	b := &builder{sql: map[sqltext.Key]sqltext.Text{}}
	bucket := newBucket(t.cfg.Rate, time.Now())
	tick := time.NewTicker(drainEvery)
	defer tick.Stop()

	// Start the export goroutine; run waits for it before it ends.
	batches := make(chan *batch, maxBatches)
	var wg sync.WaitGroup
	wg.Go(func() { t.send(batches) })

	for {
		select {
		case <-tick.C:
			t.drain(b, batches, bucket)
			if len(b.spans) > 0 && time.Since(b.first) >= batchWait {
				t.ship(b, batches)
			}
		case <-t.stop:
			// Within the close limit: take what is queued, hand over the
			// batch, then let the export goroutine send all and end.
			t.drain(b, batches, bucket)
			t.handOver(b, batches)
			close(batches)
			wg.Wait()

			return
		}
	}
}

// drain takes every trace in the queue, shipping a batch each time it fills.
func (t *Tracer) drain(b *builder, batches chan<- *batch, bucket *bucket) {
	for {
		select {
		case r := <-t.sink.Queue:
			t.take(b, bucket, r)
			if len(b.spans) >= batchSpans {
				t.ship(b, batches)
			}
		default:
			return
		}
	}
}

// ship hands the batch to the export goroutine without waiting; when
// maxBatches wait already, its traces are dropped and counted as lost.
func (t *Tracer) ship(b *builder, batches chan<- *batch) {
	bt := b.batch
	b.reset()

	select {
	case batches <- &bt:
	default:
		t.count(func(s *stats) { s.Lost += int64(bt.traces) })
	}
}

// handOver hands the last batch to the export goroutine, waiting up to the
// close limit; past it, its traces are counted as lost.
func (t *Tracer) handOver(b *builder, batches chan<- *batch) {
	if b.traces == 0 {
		return
	}

	select {
	case batches <- &b.batch:
	case <-t.ctx.Done():
		t.count(func(s *stats) { s.Lost += int64(b.traces) })
	}
}

// send exports each batch run hands over and tries the backlog again
// every drainEvery, until batches is closed; then it sends what the
// backlog holds within the close limit. A batch the built-in exporter
// fails to send waits in the backlog, tried again with backoff.
func (t *Tracer) send(batches <-chan *batch) {
	q := &backlog{}
	tick := time.NewTicker(drainEvery)
	defer tick.Stop()

	for {
		select {
		case bt, ok := <-batches:
			if !ok {
				t.last(q)
				return
			}

			t.flush(bt, q)
		case <-tick.C:
			t.retry(q)
		}
	}
}

// take decides r: a trace Send keeps, within Rate, is built into the batch.
// Either way r goes back to the pool.
func (t *Tracer) take(b *builder, bucket *bucket, r *span.Recorder) {
	defer span.Release(r)

	// Wait for the writers that entered before the seal, then decide.
	r.Drain()
	if !t.keep(r) {
		return
	}

	if !bucket.take(time.Now()) {
		t.count(func(s *stats) { s.Limited++ })
		return
	}

	if len(b.spans) == 0 {
		b.first = time.Now()
	}

	b.add(r)
	b.traces++
	b.ends = append(b.ends, len(b.spans))
}

// keep reports whether Send keeps r.
func (t *Tracer) keep(r *span.Recorder) bool {
	for _, s := range t.cfg.Send {
		switch {
		case s == "all":
			return true
		case s == "slow" && time.Duration(r.End) > t.cfg.Slow:
			return true
		case s == "errors" && failed(r):
			return true
		}
	}

	return false
}

// failed reports whether r ended with a 5xx, a panic or an error of its
// root, or holds a failed slot of any kind but a cache call or a page
// render: SQL, an HTTP call, an app span, a push, a mail, a publish, an AI
// run, model call or tool.
func failed(r *span.Recorder) bool {
	if rootFailed(r) {
		return true
	}

	return slices.ContainsFunc(r.Slots(), func(s span.Slot) bool {
		return s.Kind != span.Cache && s.Kind != span.Page && slotFailed(s)
	})
}

// rootFailed reports whether r's root failed: a request or a message with
// a 5xx or a panic, or a command or job try that returned an error. A 4xx
// is the client's.
func rootFailed(r *span.Recorder) bool {
	if r.Kind == span.Request || r.Kind == span.Message {
		return r.Status >= 500 || r.Code == span.Panic
	}

	return r.Code != span.OK
}

// slotFailed reports whether s ended in an error: its code, or a 5xx answer
// to an HTTP call.
func slotFailed(s span.Slot) bool {
	return s.Code != span.OK || s.Kind == span.HTTP && s.Status >= 500
}

// flush sends the batch, which holds a trace, within exportWait and
// empties it. While the backlog holds traces, or when the export fails and
// may be tried again, the batch joins the backlog instead.
func (t *Tracer) flush(b *batch, q *backlog) {
	if len(q.traces) > 0 {
		t.hold(b, q)
		return
	}

	ctx, cancel := context.WithTimeout(t.ctx, exportWait)
	err := t.exp.Export(ctx, b.spans)
	cancel()
	t.oversized()

	if err != nil {
		t.count(func(s *stats) {
			s.Failed++
			s.err = err
		})

		// A batch that will never be taken is dropped, not held.
		if t.final(err) {
			t.count(func(s *stats) { s.Lost += int64(b.traces) })
			b.reset()

			return
		}

		q.failed(time.Now())
		t.hold(b, q)

		return
	}

	t.count(func(s *stats) { s.Sent += int64(b.traces) })
	b.reset()
}

// final reports whether a failed export is never tried again: the
// receiver refused it for good, or the exporter is the app's own.
func (t *Tracer) final(err error) bool {
	_, ok := errors.AsType[refused](err)

	return ok || !t.holds
}

// hold moves the batch into the backlog, counting the oldest traces it
// drops as lost, and empties the batch.
func (t *Tracer) hold(b *batch, q *backlog) {
	if n := q.push(b); n > 0 {
		t.count(func(s *stats) { s.Lost += int64(n) })
	}

	b.reset()
}

// bucket lets rate traces a second through, in bursts of up to rate; a
// rate of 0 lets all through.
type bucket struct {
	// rate is the traces per second.
	rate float64
	// tokens are the traces that may go now.
	tokens float64
	// last is when tokens was counted.
	last time.Time
}

// newBucket returns a full bucket for rate at now.
func newBucket(rate int, now time.Time) *bucket {
	return &bucket{rate: float64(rate), tokens: float64(rate), last: now}
}

// take reports whether a trace may go at now, and uses a token if so.
func (b *bucket) take(now time.Time) bool {
	if b.rate == 0 {
		return true
	}

	b.tokens = min(b.rate, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	b.last = now
	if b.tokens < 1 {
		return false
	}

	b.tokens--

	return true
}

// batch is the built spans of whole traces.
type batch struct {
	// spans are the spans.
	spans []SpanData
	// traces is the number of traces in it.
	traces int
	// ends is where each trace's spans end in spans.
	ends []int
}

// reset empties the batch; its memory goes with the batch handed over.
func (b *batch) reset() { *b = batch{} }

// builder builds the spans of kept traces into a batch.
type builder struct {
	// batch is the batch being built.
	batch
	// first is when the batch's first trace came.
	first time.Time
	// sql holds the cleaned text of each statement seen, by its engine too.
	sql map[sqltext.Key]sqltext.Text
}

// add builds r's root and spans into the batch.
func (b *builder) add(r *span.Recorder) {
	root := r.SpanID(-1)
	end := r.Base.Add(time.Duration(r.End))

	// Build the root: the request by its route, the message or the job by
	// its name, or the command.
	sd := SpanData{TraceID: r.TraceID, SpanID: root, Parent: r.Remote, TraceState: r.State, Start: r.Base, End: end}
	sd.Failed = rootFailed(r)
	switch r.Kind {
	case span.Request:
		// The method and path are the client's text: cut them.
		method, path := cut(r.Method, maxMethod), cut(r.Path, maxPath)
		sd.Kind, sd.Name = Server, requestName(method, r.Pattern)
		sd.Attrs = append(sd.Attrs, slog.String("http.request.method", method), slog.String("url.path", path), slog.Int("http.response.status_code", r.Status), slog.String("velocity.request_id", r.RequestID))
		if _, path := cutMethod(r.Pattern); path != "" {
			sd.Attrs = append(sd.Attrs, slog.String("http.route", path))
		}
	case span.Message:
		sd.Kind, sd.Name = Consumer, "websocket "+r.Name
		sd.Attrs = append(sd.Attrs, slog.String("velocity.websocket.channel", r.Channel), slog.String("velocity.websocket.event", r.Name), slog.Int("velocity.websocket.status", r.Status))
	case span.Job:
		sd.Kind, sd.Name = Consumer, "job "+r.Name
		sd.Attrs = append(sd.Attrs, slog.String("velocity.job.name", r.Name), slog.Int64("velocity.job.id", r.JobID), slog.Int("velocity.job.attempt", r.Attempt))
	case span.Run:
		// The run continues the request's trace under the request's root.
		sd.Kind, sd.Name = Internal, r.Name
	case span.MCP:
		// An MCP request served over stdio, named by method and target; a
		// tool call names its tool.
		sd.Kind, sd.Name = Server, r.Name
		method, target, _ := strings.Cut(r.Name, " ")
		sd.Attrs = append(sd.Attrs, slog.String("mcp.method.name", method))
		if method == "tools/call" && target != "" {
			sd.Attrs = append(sd.Attrs, slog.String("gen_ai.tool.name", target))
		}

		// The id and version are the client's text: cut them.
		if r.RequestID != "" {
			sd.Attrs = append(sd.Attrs, slog.String("jsonrpc.request.id", cut(r.RequestID, maxMCPText)))
		}

		if r.Version != "" {
			sd.Attrs = append(sd.Attrs, slog.String("mcp.protocol.version", cut(r.Version, maxMCPText)))
		}
	default:
		sd.Kind, sd.Name = Internal, r.Name
		sd.Attrs = append(sd.Attrs, slog.String("velocity.command", r.Name))
	}

	if sd.Failed {
		sd.Attrs = append(sd.Attrs, slog.String("error.type", errorType(r)))
	}

	if n := r.Over(); n > 0 {
		sd.Attrs = append(sd.Attrs, slog.Int("velocity.trace.dropped_spans", n))
	}

	cutValues(sd.Attrs)
	b.spans = append(b.spans, sd)

	// Build each span under its parent.
	for i, s := range r.Slots() {
		b.spans = append(b.spans, b.slot(r, int32(i), s, end))
	}
}

// slot builds span i of r; one that had not ended ends with the trace.
func (b *builder) slot(r *span.Recorder, i int32, s span.Slot, end time.Time) SpanData {
	sd := SpanData{TraceID: r.TraceID, SpanID: r.SpanID(i), Parent: r.SpanID(s.Parent), TraceState: r.State, Start: r.Base.Add(time.Duration(s.Start)), End: end, Failed: slotFailed(s)}
	if s.Done {
		sd.End = r.Base.Add(time.Duration(s.End))
	} else {
		sd.Attrs = append(sd.Attrs, slog.Bool("velocity.span.unfinished", true))
	}

	switch s.Kind {
	case span.DB:
		q := b.cleanSQL(s.Name, s.Detail)
		sd.Kind, sd.Name = Client, q.Op
		sd.Attrs = append(sd.Attrs, slog.String("db.system.name", dbSystem(s.Detail)), slog.String("db.query.text", q.Text))
	case span.Cache:
		sd.Kind, sd.Name = Client, "cache "+s.Name
		sd.Attrs = append(sd.Attrs, slog.String("velocity.cache.space", s.Detail))
		if s.Name == "get" {
			sd.Attrs = append(sd.Attrs, slog.Bool("velocity.cache.hit", s.Status == 1))
		}
	case span.HTTP:
		sd.Kind, sd.Name = Client, s.Name
		sd.Attrs = append(sd.Attrs, slog.String("http.request.method", s.Name), slog.String("server.address", s.Detail))
		if s.Status != 0 {
			sd.Attrs = append(sd.Attrs, slog.Int("http.response.status_code", int(s.Status)))
		}
	case span.Page:
		sd.Kind, sd.Name = Internal, "page "+s.Name
		sd.Attrs = append(sd.Attrs, slog.String("velocity.page.component", s.Name))
	case span.Push:
		sd.Kind, sd.Name = Producer, "push "+s.Name
		sd.Attrs = append(sd.Attrs, slog.String("velocity.job.name", s.Name))
	case span.Mail:
		sd.Kind, sd.Name = Client, "mail send"
		sd.Attrs = append(sd.Attrs, slog.String("velocity.mail.driver", s.Name))
		if s.Detail != "" {
			sd.Attrs = append(sd.Attrs, slog.String("server.address", s.Detail))
		}

		if s.Status != 0 {
			sd.Attrs = append(sd.Attrs, slog.Int("velocity.mail.reply_code", int(s.Status)))
		}
	case span.Publish:
		sd.Kind, sd.Name = Producer, "sse publish"
		sd.Attrs = append(sd.Attrs, slog.String("velocity.sse.channel", s.Name))
		if s.Detail != "" {
			sd.Attrs = append(sd.Attrs, slog.String("velocity.sse.event", s.Detail))
		}
	case span.Model:
		// A model call goes out to a provider; package ai names it, such as
		// chat claude-sonnet-4-5, and gives its gen_ai attributes.
		sd.Kind, sd.Name = Client, s.Name
		sd.Attrs = appendArgs(sd.Attrs, s.Args)
	case span.MCP, span.MCPCall:
		// An MCP request served inside an HTTP request, or one sent out;
		// package mcp names it, such as tools/call deploy, and gives its
		// mcp attributes.
		sd.Kind, sd.Name = Server, s.Name
		if s.Kind == span.MCPCall {
			sd.Kind = Client
		}

		sd.Attrs = appendArgs(sd.Attrs, s.Args)
	default:
		// An app span, an AI run or a tool: named and described by its caller.
		sd.Kind, sd.Name = Internal, s.Name
		sd.Attrs = appendArgs(sd.Attrs, s.Args)
	}

	if sd.Failed {
		typ := s.Code.String()
		if s.Code == span.OK {
			typ = strconv.Itoa(int(s.Status))
		}

		sd.Attrs = append(sd.Attrs, slog.String("error.type", typ))
	}

	cutValues(sd.Attrs)

	return sd
}

// appendArgs adds the attributes of args, key-value pairs as for slog, to
// attrs, keeping room for error.type within maxAttrs.
func appendArgs(attrs []slog.Attr, args []any) []slog.Attr {
	group := slog.Group("", args...).Value.Group()

	return append(attrs, group[:min(len(group), maxAttrs-1-len(attrs))]...)
}

// cutValues cuts each value of attrs sent as text to maxValue bytes.
func cutValues(attrs []slog.Attr) {
	for i, a := range attrs {
		switch v := a.Value.Resolve(); v.Kind() {
		case slog.KindBool, slog.KindInt64, slog.KindUint64, slog.KindFloat64, slog.KindDuration, slog.KindTime:
		default:
			if s := v.String(); len(s) > maxValue {
				attrs[i] = slog.String(a.Key, cut(s, maxValue))
			}
		}
	}
}

// The longest client text a span keeps; longer is cut, so a long path
// cannot grow the backlog.
const (
	maxMethod = 64
	maxPath   = 2048
	// maxMCPText bounds an MCP root's JSON-RPC id and protocol version.
	maxMCPText = 128
)

// The most a span keeps of the app's attributes: their count, with the
// span's own, and the bytes of a value sent as text.
const (
	maxAttrs = 128
	maxValue = 4 << 10
)

// cut returns a copy of s up to n bytes, at a UTF-8 boundary, with ...
// after when cut. It always copies: a short path can still point into a
// long request line, which the backlog would then keep alive.
func cut(s string, n int) string {
	if len(s) <= n {
		return strings.Clone(s)
	}

	// Step back to the start of a rune, at most the bytes one can take.
	for range utf8.UTFMax - 1 {
		if utf8.RuneStart(s[n]) {
			break
		}

		n--
	}

	return s[:n] + "..."
}

// requestName returns the root's name: the route, with the method when the
// route has none, or the method alone without a route.
func requestName(method, pattern string) string {
	m, path := cutMethod(pattern)
	switch {
	case path == "":
		return method
	case m == "":
		return method + " " + path
	}

	return pattern
}

// cutMethod splits a ServeMux pattern into its method and the rest.
func cutMethod(pattern string) (method, rest string) {
	if m, rest, ok := strings.Cut(pattern, " "); ok {
		return m, strings.TrimLeft(rest, " ")
	}

	return "", pattern
}

// errorType names how a root failed: panic, its status, or its code.
func errorType(r *span.Recorder) string {
	if r.Code == span.Panic || r.Status < 500 {
		return r.Code.String()
	}

	return strconv.Itoa(r.Status)
}

// dbSystem returns the OTel name of a db engine.
func dbSystem(engine string) string {
	if engine == "postgres" {
		return "postgresql"
	}

	return engine
}

// oversized counts as lost the spans the OTLP exporter dropped as too big
// for one request.
func (t *Tracer) oversized() {
	if o, ok := t.exp.(*otlp); ok {
		if n := o.oversize.Swap(0); n > 0 {
			t.count(func(s *stats) { s.Lost += n })
		}
	}
}
