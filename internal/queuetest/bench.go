package queuetest

import (
	"context"
	"io"
	"testing"
	"time"

	"go.vel.build/velocity/log"
	"go.vel.build/velocity/queue"
)

// Bench runs the queue benchmarks on the queues open makes, each a new
// queue on one store:
//
//   - Push: one job pushed, outside a transaction.
//   - Job: one job claimed, run by a handler that does nothing, and
//     removed, through Work.
//   - IdlePoll: one claim with no job due, the call each process makes
//     every Poll while idle.
//   - Throughput: jobs a second through Start at the default 10 workers.
func Bench(b *testing.B, open func(b *testing.B) func() *queue.Queue) {
	nothing := func(context.Context, welcome) error { return nil }

	b.Run("Push", func(b *testing.B) {
		q := open(b)()
		defer q.Close()
		ctx := b.Context()
		for b.Loop() {
			if err := q.Push(ctx, nil, welcome{UserID: 1}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Job", func(b *testing.B) {
		q := open(b)()
		defer q.Close()
		queue.Handle(q.Workers(), nothing)

		// The jobs must be there before the clock starts, so this one
		// counts b.N itself.
		fill(b, q, b.N)
		b.ResetTimer()
		if n, err := q.Workers().Work(b.Context(), nil); err != nil || n != b.N {
			b.Fatalf("Work = %d, %v", n, err)
		}
	})

	b.Run("IdlePoll", func(b *testing.B) {
		q := open(b)()
		defer q.Close()
		queue.Handle(q.Workers(), nothing)
		if err := q.Push(b.Context(), nil, welcome{}, queue.Delay(time.Hour)); err != nil {
			b.Fatal(err)
		}

		for b.Loop() {
			if n, err := q.Workers().Work(b.Context(), nil); err != nil || n != 0 {
				b.Fatalf("Work = %d, %v", n, err)
			}
		}
	})

	b.Run("Throughput", func(b *testing.B) {
		const jobs = 2000
		mk := open(b)
		done := make(chan struct{}, jobs)
		var took time.Duration
		for b.Loop() {
			q := mk()
			fill(b, q, jobs)
			queue.Handle(q.Workers(), func(context.Context, welcome) error {
				done <- struct{}{}
				return nil
			})

			start := time.Now()
			q.Workers().Start(b.Context())
			for range jobs {
				<-done
			}

			took += time.Since(start)
			q.Close()
		}

		b.ReportMetric(float64(jobs*b.N)/took.Seconds(), "jobs/s")
	})
}

// fill pushes n jobs to q.
func fill(b *testing.B, q *queue.Queue, n int) {
	b.Helper()
	for i := range n {
		if err := q.Push(b.Context(), nil, welcome{UserID: int64(i)}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchDB returns the opener Bench takes for the database driver, on a new
// database open names, with the jobs table.
func BenchDB(open Open) func(b *testing.B) func() *queue.Queue {
	return func(b *testing.B) func() *queue.Queue {
		s := newSuite(b, open)
		e := s.setup(b, queue.DefaultConfig())

		return func() *queue.Queue {
			q, err := queue.Open(b.Context(), e.app)
			if err != nil {
				b.Fatal(err)
			}

			return q
		}
	}
}

// BenchConfig returns the opener Bench takes for the driver cfg names: each
// queue is opened on cfg, for an app that logs nowhere.
func BenchConfig(cfg queue.Config) func(b *testing.B) func() *queue.Queue {
	return func(b *testing.B) func() *queue.Queue {
		l, err := newLog(log.DefaultConfig(), io.Discard)
		if err != nil {
			b.Fatal(err)
		}

		app := appOn(b, l, cfg, nil)

		return func() *queue.Queue {
			q, err := queue.Open(b.Context(), app)
			if err != nil {
				b.Fatal(err)
			}

			return q
		}
	}
}
