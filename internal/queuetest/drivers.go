package queuetest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/queuehook"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/queue"
)

// init registers a driver whose store refuses every push, for the job a
// store loses after a commit.
func init() { queue.Register(refusing{}) }

// refusing opens a store that refuses every push.
type refusing struct{}

// Name returns queuetest-refusing.
func (refusing) Name() string { return "queuetest-refusing" }

// Open returns a store that refuses every push.
func (refusing) Open(context.Context, queue.Config) (queue.Store, error) { return refusingStore{}, nil }

// refusingStore refuses every push and every call the commands make.
type refusingStore struct{ queue.Store }

// errDown is the refusing store's error.
var errDown = errors.New("store down")

// Push refuses.
func (refusingStore) Push(context.Context, ...queue.Record) error { return errDown }

// Counts refuses.
func (refusingStore) Counts(context.Context) ([]queue.Count, error) { return nil, errDown }

// Failed refuses.
func (refusingStore) Failed(context.Context, int) ([]queue.Record, error) { return nil, errDown }

// Revive refuses.
func (refusingStore) Revive(context.Context, int64, string) (int64, error) { return 0, errDown }

// Drop refuses.
func (refusingStore) Drop(context.Context, int64) (bool, error) { return false, errDown }

// Close does nothing.
func (refusingStore) Close() error { return nil }

// testStores runs the store suite on the database driver's store.
func (s *suite) testStores(t *testing.T) {
	Stores(t, map[string]func(t *testing.T) Harness{
		"database": func(t *testing.T) Harness {
			e := s.setup(t, queue.DefaultConfig())

			return Harness{Store: queuehook.Store(e.q).(queue.Store), Advance: time.Sleep}
		},
	})
}

// other opens a queue on driver, with no database, logging to the
// returned buffer and listening for Pushed.
func other(t testing.TB, driver string) (*queue.Queue, *buffer, *atomic.Int32) {
	t.Helper()
	logs := &buffer{}
	l, err := newLog(log.DefaultConfig(), logs)
	if err != nil {
		t.Fatal(err)
	}

	cfg := queue.DefaultConfig()
	cfg.Driver = driver
	app := appOn(t, l, cfg, nil)
	var got atomic.Int32
	app.Events(event.After(func(context.Context, queue.Pushed) { got.Add(1) }))
	q, err := queue.Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { q.Close() })

	return q, logs, &got
}

// counted returns the jobs q's store holds.
func counted(t testing.TB, q *queue.Queue) int64 {
	t.Helper()
	cs, err := queuehook.Store(q).(queue.Store).Counts(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	n := int64(0)
	for _, c := range cs {
		n += c.Ready + c.Running + c.Failed
	}

	return n
}

// testAfterCommit checks that a driver that cannot join the transaction
// sends a job pushed in one once it commits, never after a rollback, and
// at once without one.
func (s *suite) testAfterCommit(t T) {
	d := s.openDB(t, s.open(t))
	q, _, pushed := other(t, "memory")
	ctx := t.Context()

	// Committed: sent after the commit, not before.
	err := d.Tx(ctx, func(tx *db.Tx) error {
		if err := q.Push(ctx, tx, welcome{UserID: 1}); err != nil {
			return err
		}

		if counted(t, q) != 0 {
			t.Error("a job was sent before its transaction committed")
		}

		return nil
	})
	if err != nil || counted(t, q) != 1 {
		t.Fatalf("after the commit: %v, %d jobs", err, counted(t, q))
	}

	// Rolled back: never sent.
	stop := errors.New("stop")
	err = d.Tx(ctx, func(tx *db.Tx) error {
		if err := q.Push(ctx, tx, welcome{UserID: 2}); err != nil {
			return err
		}

		return stop
	})
	if !errors.Is(err, stop) || counted(t, q) != 1 {
		t.Fatalf("after the rollback: %v, %d jobs", err, counted(t, q))
	}

	// A *db.DB or nil: sent at once.
	if err := errors.Join(q.Push(ctx, d, welcome{UserID: 3}), q.Push(ctx, nil, welcome{UserID: 4})); err != nil || counted(t, q) != 3 {
		t.Fatalf("without a transaction: %v, %d jobs", err, counted(t, q))
	}

	if n := q.Workers(); n == nil {
		t.Fatal("no workers")
	}

	queue.Handle(q.Workers(), func(context.Context, welcome) error { return nil })
	if n, err := q.Workers().Work(ctx, d); n != 3 || err != nil {
		t.Fatalf("Work = %d, %v", n, err)
	}

	time.Sleep(50 * time.Millisecond)
	if pushed.Load() != 3 {
		t.Fatalf("%d Pushed events, want 3", pushed.Load())
	}
}

// lostDriver is the driver testLost pushes through; the suite's own tests
// replace it.
var lostDriver = "queuetest-refusing"

// testLost checks that a store that refuses a job after the commit loses
// it, and says so, while a push without a transaction returns the error.
func (s *suite) testLost(t T) {
	d := s.openDB(t, s.open(t))
	q, logs, _ := other(t, lostDriver)
	ctx := t.Context()
	err := d.Tx(ctx, func(tx *db.Tx) error { return q.Push(ctx, tx, welcome{UserID: 1}) })
	if err != nil {
		t.Fatal(err)
	}

	has(t, logs.String(), "level=ERROR", `msg="queue: job lost: push after commit failed"`, "job=welcome_mail", `error="store down"`)
	if err := q.Push(ctx, nil, welcome{}); err == nil || err.Error() != "queue: push welcome_mail: store down" {
		t.Fatalf("Push = %v", err)
	}
}

// testOtherCommands checks the commands on a driver with no database: the
// table command says it has nothing to write, and the rest work.
func (s *suite) testOtherCommands(t testing.TB) {
	otherCommands(t, "", "memory", "queuetest-refusing", "nope")
}

// otherCommands is OtherCommands on the database url, "" for none, and the
// drivers that work, refuse every call and are missing.
func otherCommands(t testing.TB, url, working, refusing, missing string) {
	cfg := queue.DefaultConfig()
	cfg.Driver = working
	ran := false
	handle := func(w *queue.Workers, d *db.DB) {
		if d != nil {
			t.Error("a database was opened for the memory driver")
		}

		queue.Handle(w, func(context.Context, welcome) error {
			ran = true
			return nil
		})
	}

	for _, args := range [][]string{{"queue", "table", "--dir", t.TempDir()}, {"queue", "status"}, {"queue", "work", "--once"}} {
		if _, err := commandWith(t.Context(), t, url, cfg, handle, args...); err != nil {
			t.Errorf("%v = %v", args, err)
		}
	}

	if ran {
		t.Error("a job ran on a new, empty memory store")
	}

	// A store that refuses: each command returns its error.
	cfg.Driver = refusing
	for _, args := range [][]string{{"queue", "status"}, {"queue", "retry", "1"}, {"queue", "drop", "1"}} {
		if _, err := commandWith(t.Context(), t, url, cfg, handle, args...); !errors.Is(err, errDown) {
			t.Errorf("%v on a refusing store = %v", args, err)
		}
	}

	// An unknown driver.
	cfg.Driver = missing
	if _, err := commandWith(t.Context(), t, url, cfg, handle, "queue", "status"); !errors.Is(err, queue.ErrNoDriver) || !strings.Contains(err.Error(), missing) {
		t.Fatalf("status on driver %s = %v", missing, err)
	}
}

// testClaimBytes checks that one claim reads at most 64 MiB of payloads and
// trace headers, as a store's own cut of each gives them; the rows past it
// stay due for the next claim.
func (s *suite) testClaimBytes(t T) {
	// Plant 17 rows each over Postgres's 4 MiB cut.
	e := s.setup(t, queue.DefaultConfig())
	big := `"` + strings.Repeat("x", 4400000) + `"`
	for range 17 {
		if _, err := db.Exec(t.Context(), e.d, `INSERT INTO jobs (name, payload) VALUES ('welcome_mail', $1)`, big); err != nil {
			t.Fatal(err)
		}
	}

	// Claim them all at once, then again for what is left.
	st := queuehook.Store(e.q).(queue.Store)
	leases := map[string]time.Duration{"welcome_mail": time.Minute}
	var counts []int
	for range 2 {
		recs, err := st.Claim(t.Context(), []string{"default"}, leases, 1000)
		if err != nil {
			t.Fatal(err)
		}

		size := 0
		for _, r := range recs {
			size += len(r.Payload) + len(r.Traceparent) + len(r.Tracestate)
		}

		if size > 64<<20 {
			t.Fatalf("one claim read %d bytes, over 64 MiB", size)
		}

		counts = append(counts, len(recs))
	}

	// Postgres cuts each at 4 MiB, so 15 fit; SQLite cuts at 64 KiB.
	want := []int{17, 0}
	if e.d.Engine() == db.Postgres {
		want = []int{15, 2}
	}

	if !slices.Equal(counts, want) {
		t.Errorf("claims took %v rows, want %v", counts, want)
	}
}
