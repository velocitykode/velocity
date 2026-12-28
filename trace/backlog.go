package trace

import (
	"context"
	"time"
)

// The most the backlog holds while the receiver is down: 8192 spans keep
// at least 31 traces of up to 257 spans and often hundreds, and the bytes
// of their text, counted roughly, stay under 8 MiB however long it is.
const (
	maxBacklog      = 8192
	maxBacklogBytes = 8 << 20
)

// spanBytes is what a span counts for beside its text.
const spanBytes = 128

// The wait between tries of the backlog: it starts at backlogBase and
// doubles up to backlogMax. Tests change them.
var (
	backlogBase = time.Second
	backlogMax  = 30 * time.Second
)

// backlog holds the traces whose export failed, oldest first, until the
// receiver takes them. Only the tracer's goroutine uses it.
type backlog struct {
	// traces are the spans of each trace.
	traces [][]SpanData
	// sizes are the bytes of each trace, roughly.
	sizes []int
	// spans and bytes count what is held.
	spans, bytes int
	// tries counts the failed tries since the last success.
	tries int
	// next is when to try again.
	next time.Time
}

// push adds the traces of b to the backlog, dropping the oldest past
// maxBacklog spans or maxBacklogBytes, and returns how many it dropped.
func (q *backlog) push(b *batch) int {
	start := 0
	for _, end := range b.ends {
		tr := append([]SpanData(nil), b.spans[start:end]...)
		size := traceBytes(tr)
		q.traces, q.sizes = append(q.traces, tr), append(q.sizes, size)
		q.spans += len(tr)
		q.bytes += size
		start = end
	}

	dropped := 0
	for q.spans > maxBacklog || q.bytes > maxBacklogBytes {
		q.drop(1)
		dropped++
	}

	return dropped
}

// traceBytes returns the bytes of the spans' text, and spanBytes each.
func traceBytes(spans []SpanData) int {
	n := 0
	for _, s := range spans {
		n += spanBytes + len(s.Name) + len(s.TraceState)
		for _, a := range s.Attrs {
			n += len(a.Key) + len(a.Value.String())
		}
	}

	return n
}

// failed sets the wait before the next try.
func (q *backlog) failed(now time.Time) {
	q.next = now.Add(min(backlogMax, backlogBase<<min(q.tries, 16)))
	q.tries++
}

// chunk returns the oldest traces up to batchSpans spans, at least one, and
// their spans in one slice.
func (q *backlog) chunk() (n int, spans []SpanData) {
	for n < len(q.traces) && (n == 0 || len(spans)+len(q.traces[n]) <= batchSpans) {
		spans = append(spans, q.traces[n]...)
		n++
	}

	return n, spans
}

// drop removes the n oldest traces.
func (q *backlog) drop(n int) {
	for i := range n {
		q.spans -= len(q.traces[i])
		q.bytes -= q.sizes[i]
		q.traces[i] = nil
	}

	q.traces, q.sizes = q.traces[n:], q.sizes[n:]
}

// retry sends one chunk of the backlog when its wait is over.
func (t *Tracer) retry(q *backlog) {
	if len(q.traces) == 0 || time.Now().Before(q.next) {
		return
	}

	t.sendChunk(q, exportWait)
}

// sendChunk exports the oldest chunk within wait; it reports whether the
// chunk left the backlog: taken, or refused for good and dropped.
func (t *Tracer) sendChunk(q *backlog, wait time.Duration) bool {
	n, spans := q.chunk()
	ctx, cancel := context.WithTimeout(t.ctx, wait)
	err := t.exp.Export(ctx, spans)
	cancel()

	if err != nil {
		t.count(func(s *stats) {
			s.Failed++
			s.err = err
		})

		// A chunk that will never be taken must not hold up the rest.
		if t.final(err) {
			q.drop(n)
			t.count(func(s *stats) { s.Lost += int64(n) })

			return true
		}

		q.failed(time.Now())

		return false
	}

	q.drop(n)
	q.tries, q.next = 0, time.Time{}
	t.count(func(s *stats) { s.Sent += int64(n) })

	return true
}

// last sends what the backlog holds until it is empty or the tracer's
// context ends at the close limit, waiting the backlog's time between
// tries, and counts the rest as lost.
func (t *Tracer) last(q *backlog) {
	for len(q.traces) > 0 && t.ctx.Err() == nil {
		if !t.sendChunk(q, closeWait) {
			sleep(t.ctx, time.Until(q.next))
		}
	}

	t.count(func(s *stats) { s.Lost += int64(len(q.traces)) })
}
