package trace

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"go.vel.build/velocity/internal/span"
)

// flaky is an exporter that refuses while down, and blocks until its
// context ends while hang is set, as a receiver that never answers.
type flaky struct {
	mu    sync.Mutex
	down  bool
	hang  bool
	tries int
	sent  []SpanData
}

// Export keeps spans unless down or hanging.
func (f *flaky) Export(ctx context.Context, spans []SpanData) error {
	f.mu.Lock()
	f.tries++
	down, hang := f.down, f.hang
	f.mu.Unlock()

	switch {
	case hang:
		<-ctx.Done()
		return ctx.Err()
	case down:
		return errors.New("receiver down")
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, spans...)

	return nil
}

// set changes the receiver's state.
func (f *flaky) set(down, hang bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down, f.hang = down, hang
}

// roots returns the root spans sent.
func (f *flaky) roots() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	n := 0
	for _, s := range f.sent {
		if s.Parent == ([8]byte{}) {
			n++
		}
	}

	return n
}

// TestBacklog checks that traces the receiver refused wait in the backlog,
// that new batches join it while it waits, and that they all arrive once
// the receiver is back.
func TestBacklog(t *testing.T) {
	// No try of the backlog while the batches come.
	old := backlogBase
	backlogBase = 10 * time.Second
	t.Cleanup(func() { backlogBase = old })

	synctest.Test(t, func(t *testing.T) {
		f := &flaky{down: true}
		tr := start(all(), f, true)

		// Three traces while the receiver is down.
		request(tr, "a", 200, span.OK, nil)
		time.Sleep(batchWait + drainEvery)
		synctest.Wait()
		tries := f.tries
		request(tr, "b", 200, span.OK, nil)
		request(tr, "c", 200, span.OK, nil)
		time.Sleep(batchWait + drainEvery)
		synctest.Wait()
		if f.tries != tries || f.roots() != 0 {
			t.Fatalf("a batch was sent while the backlog waited: %d tries", f.tries)
		}

		// The receiver comes back: the backlog goes at its next try.
		f.set(false, false)
		time.Sleep(backlogMax)
		synctest.Wait()
		if f.roots() != 3 {
			t.Fatalf("sent %d of 3 traces", f.roots())
		}

		if err := tr.Close(); err != nil || tr.counts().Sent != 3 || tr.counts().Lost != 0 {
			t.Fatalf("Close = %v, stats %+v", err, tr.counts())
		}
	})
}

// TestBacklogFull checks that a full backlog drops its oldest traces and
// counts them.
func TestBacklogFull(t *testing.T) {
	// Spans of traces named by their first span's name.
	b := &builder{}
	for i := range 40 {
		for range 256 {
			b.spans = append(b.spans, SpanData{Name: string(rune('A' + i))})
		}

		b.traces++
		b.ends = append(b.ends, len(b.spans))
	}

	q := &backlog{}
	if n := q.push(&b.batch); n != 8 || q.spans != maxBacklog || q.traces[0][0].Name != "I" {
		t.Fatalf("dropped %d, holds %d spans, oldest %q", n, q.spans, q.traces[0][0].Name)
	}

	// Through the tracer, the drops count as lost.
	tr := &Tracer{}
	b.reset()
	tr.hold(&b.batch, q)
	if tr.totals.Lost != 0 || len(b.spans) != 0 {
		t.Fatal("empty batch dropped traces")
	}

	for range 40 {
		b.spans = append(b.spans, make([]SpanData, 256)...)
		b.ends = append(b.ends, len(b.spans))
	}

	tr.hold(&b.batch, q)
	if tr.totals.Lost != 40 {
		t.Fatalf("lost %d, want 40", tr.totals.Lost)
	}

	// The backoff doubles up to backlogMax.
	q = &backlog{}
	now := time.Unix(0, 0)
	for range 10 {
		q.failed(now)
	}

	if q.next.Sub(now) != backlogMax {
		t.Fatalf("wait %v after 10 tries", q.next.Sub(now))
	}
}

// TestCloseCap checks that Close gives all sending 5s: an export that hangs
// is cut at the limit, what waits counts as not sent, and an exporter that
// ignores its context cannot hold Close past closeGrace more.
func TestCloseCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A receiver that never answers, with traces in flight and queued.
		f := &flaky{hang: true}
		tr := start(all(), f, true)

		request(tr, "a", 200, span.OK, nil)
		time.Sleep(batchWait + drainEvery)
		request(tr, "b", 200, span.OK, nil)

		begin := time.Now()
		err := tr.Close()
		e, ok := errors.AsType[*ExportError](err)
		if took := time.Since(begin); took != closeWait || !ok || e.Traces != 2 || !errors.Is(err, context.Canceled) {
			t.Fatalf("Close = %v after %v", err, took)
		}

		// A receiver that is down: Close tries until the limit.
		f = &flaky{down: true}
		tr = start(all(), f, true)
		request(tr, "c", 200, span.OK, nil)
		begin = time.Now()
		if err := tr.Close(); err == nil || time.Since(begin) > closeWait || f.tries < 2 {
			t.Fatalf("Close = %v after %v, %d tries", err, time.Since(begin), f.tries)
		}

		// An exporter that ignores its context.
		release := make(chan struct{})
		tr, _ = New(all(), exporterFunc(func(context.Context, []SpanData) error {
			<-release
			return nil
		}))
		request(tr, "d", 200, span.OK, nil)
		begin = time.Now()
		tr.Close()
		if took := time.Since(begin); took != closeWait+closeGrace {
			t.Fatalf("Close took %v", took)
		}

		close(release)
	})
}

// exporterFunc is a func as an Exporter.
type exporterFunc func(context.Context, []SpanData) error

func (f exporterFunc) Export(ctx context.Context, spans []SpanData) error { return f(ctx, spans) }

// TestBacklogBytes checks that the backlog also drops its oldest traces
// past maxBacklogBytes, and that client text is cut.
func TestBacklogBytes(t *testing.T) {
	// Traces of one span with 1 MiB of text each: 8 fit.
	big := strings.Repeat("x", 1<<20)
	b := &builder{}
	for range 10 {
		b.spans = append(b.spans, SpanData{Name: "GET", Attrs: []slog.Attr{slog.String("k", big)}})
		b.ends = append(b.ends, len(b.spans))
	}

	q := &backlog{}
	if n := q.push(&b.batch); n != 3 || q.bytes > maxBacklogBytes || len(q.traces) != 7 {
		t.Fatalf("dropped %d, holds %d bytes in %d traces", n, q.bytes, len(q.traces))
	}

	// A short path from a long request line is copied, so the line is not
	// kept.
	line := "/a?" + strings.Repeat("q", 1<<20)
	if got := cut(line[:2], maxPath); got != "/a" || unsafe.StringData(got) == unsafe.StringData(line) {
		t.Fatal("cut kept the request line")
	}

	// A long path or method is cut.
	if got := cut(strings.Repeat("/a", maxPath), maxPath); len(got) != maxPath+3 || !strings.HasSuffix(got, "...") || cut("GET", maxMethod) != "GET" {
		t.Fatalf("cut to %d bytes", len(got))
	}
}

// TestRefused checks that a batch or a held chunk the receiver refuses for
// good is dropped and counted, not tried again.
func TestRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A receiver that refuses every batch for good.
		var tries atomic.Int32
		tr := start(all(), exporterFunc(func(context.Context, []SpanData) error {
			tries.Add(1)
			return refused{errors.New("status 400")}
		}), true)
		request(tr, "a", 200, span.OK, nil)
		time.Sleep(batchWait + drainEvery)
		synctest.Wait()
		time.Sleep(backlogMax)
		synctest.Wait()
		if s := tr.counts(); tries.Load() != 1 || s.Lost != 1 {
			t.Fatalf("%d tries, stats %+v", tries.Load(), s)
		}

		tr.Close()

		// A held trace the receiver then refuses for good leaves the
		// backlog.
		f := &flaky{down: true}
		var refuse atomic.Bool
		tr = start(all(), exporterFunc(func(ctx context.Context, spans []SpanData) error {
			if refuse.Load() {
				return refused{errors.New("status 400")}
			}

			return f.Export(ctx, spans)
		}), true)
		request(tr, "b", 200, span.OK, nil)
		time.Sleep(batchWait + drainEvery)
		synctest.Wait()
		refuse.Store(true)
		time.Sleep(backlogMax)
		synctest.Wait()
		if s := tr.counts(); s.Lost != 1 {
			t.Fatalf("stats %+v", s)
		}

		tr.Close()
	})
}

// TestOwnExporter checks that a failed export of an app's own exporter is
// dropped at once and counted, never held or tried again, while running
// and at Close.
func TestOwnExporter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &flaky{down: true}
		tr, err := New(all(), f)
		if err != nil {
			t.Fatal(err)
		}

		// A batch fails while running: lost, and not tried again.
		request(tr, "a", 200, span.OK, nil)
		time.Sleep(batchWait + drainEvery)
		synctest.Wait()
		time.Sleep(backlogMax)
		synctest.Wait()
		if s := tr.counts(); f.tries != 1 || s.Lost != 1 || s.Failed != 1 {
			t.Fatalf("%d tries, stats %+v", f.tries, s)
		}

		// The batch left at Close fails once and is lost; Close counts both.
		request(tr, "b", 200, span.OK, nil)
		begin := time.Now()
		err = tr.Close()
		e, ok := errors.AsType[*ExportError](err)
		if !ok || e.Traces != 2 || f.tries != 2 || time.Since(begin) != 0 {
			t.Fatalf("Close = %v after %v, %d tries", err, time.Since(begin), f.tries)
		}
	})
}
