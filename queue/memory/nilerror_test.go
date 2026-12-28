package memory

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/queuehook"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/queue"
)

// fieldError is an error whose Error reads a field, so it panics on nil.
type fieldError struct{ msg string }

// Error returns the message.
func (e *fieldError) Error() string { return e.msg }

// causeError is an error whose Unwrap alone reads a field.
type causeError struct{ cause error }

// Error returns a fixed text.
func (e *causeError) Error() string { return "cause" }

// Unwrap returns the cause.
func (e *causeError) Unwrap() error { return e.cause }

// nilJob is a job that returns a nil pointer as its error, by Kind.
type nilJob struct{ Kind string }

// JobName names it.
func (nilJob) JobName() string { return "nil_job" }

// TestNilPointerError checks that a job whose error is a nil pointer fails
// like one that panics, in Work and in a background worker: it has all its
// tries, and one with Stop.
func TestNilPointerError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Open a queue whose jobs have three tries, or one with Stop.
		l, err := log.NewWriter(log.DefaultConfig(), io.Discard)
		if err != nil {
			t.Fatal(err)
		}

		cfg := queue.DefaultConfig()
		cfg.Driver = "memory"
		q, err := queue.Open(t.Context(), apptest.New(t, l, apptest.Fields("Queue", cfg)))
		if err != nil {
			t.Fatal(err)
		}

		queue.Handle(q.Workers(), func(_ context.Context, j nilJob) error {
			var field *fieldError
			var cause *causeError
			switch j.Kind {
			case "stop":
				return queue.Stop(field)
			case "stop unwrap":
				return queue.Stop(cause)
			default:
				return field
			}
		}, queue.Tries(3))

		// Run one job of each kind with Work, then with the workers.
		push := func() {
			for _, kind := range []string{"stop", "stop unwrap", "plain"} {
				if err := q.Push(t.Context(), nil, nilJob{kind}); err != nil {
					t.Fatal(err)
				}
			}
		}

		push()
		if n, err := q.Workers().Work(t.Context(), nil); n != 3 || err == nil {
			t.Fatalf("Work = %d, %v, want 3 failed jobs", n, err)
		}

		push()
		q.Workers().Start(t.Context())
		time.Sleep(time.Hour)
		if err := q.Close(); err != nil {
			t.Fatal(err)
		}

		// Each is kept as failed, with the panic as its error.
		recs, err := queuehook.Store(q).(queue.Store).Failed(t.Context(), 10)
		if err != nil || len(recs) != 6 {
			t.Fatalf("Failed = %d jobs, %v, want 6", len(recs), err)
		}

		tries := map[int]int{}
		for _, r := range recs {
			tries[r.Attempts]++
			if want := "panic: runtime error: invalid memory address or nil pointer dereference"; r.LastError != want {
				t.Errorf("LastError = %q, want %q", r.LastError, want)
			}
		}

		if tries[1] != 4 || tries[3] != 2 {
			t.Errorf("jobs by their tries = %v, want 4 after one and 2 after three", tries)
		}
	})
}
