package queuetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/queuehook"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/queue"
)

// StopJob checks, on the driver cfg names, that a job whose handler returns
// queue.Stop is kept as failed after one try with its error, logged and
// counted, with Failed Final set, and that a retry by hand runs it again.
// d is the app's database, for the database driver; nil for the others.
func StopJob(t *testing.T, cfg queue.Config, d *db.DB) { stopJob(t, cfg, d) }

// stopJob is StopJob on any T.
func stopJob(t testing.TB, cfg queue.Config, d *db.DB) {
	ctx := t.Context()

	// An app that logs to logs and keeps the Failed events.
	logs := &buffer{}
	l, err := newLog(log.DefaultConfig(), logs)
	if err != nil {
		t.Fatal(err)
	}

	app := appOn(t, l, cfg, d)
	var mu sync.Mutex
	var failed []queue.Failed
	app.Events(event.After(func(_ context.Context, e queue.Failed) { mu.Lock(); failed = append(failed, e); mu.Unlock() }))
	q, err := queue.Open(ctx, app)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { q.Close() })

	// User 1 is refused once, then sent; user 2 stops with no reason.
	refused := errors.New("address refused")
	runs := map[int64]int{}
	queue.Handle(q.Workers(), func(_ context.Context, j welcome) error {
		runs[j.UserID]++
		switch {
		case j.UserID == 2:
			return queue.Stop(nil)
		case runs[1] == 1:
			return queue.Stop(fmt.Errorf("send: %w", refused))
		}

		return nil
	}, queue.Tries(8))

	for _, id := range []int64{1, 2} {
		if err := q.Push(ctx, nil, welcome{UserID: id}); err != nil {
			t.Fatal(err)
		}
	}

	// One try each, both kept as failed, the cause still reachable.
	n, err := q.Workers().Work(ctx, nil)
	if n != 2 || !errors.Is(err, refused) || runs[1] != 1 || runs[2] != 1 {
		t.Fatalf("Work = %d, %v; runs %v", n, err, runs)
	}

	st := queuehook.Store(q).(queue.Store)
	recs, err := st.Failed(ctx, 10)
	if err != nil || len(recs) != 2 {
		t.Fatalf("Failed = %+v, %v", recs, err)
	}

	errs := []string{recs[0].LastError, recs[1].LastError}
	slices.Sort(errs)
	if errs[0] != "send: address refused" || errs[1] != "stopped by its handler" || recs[0].Attempts != 1 || recs[1].Attempts != 1 {
		t.Fatalf("failed jobs = %+v", recs)
	}

	cs, err := st.Counts(ctx)
	if err != nil || len(cs) != 1 || cs[0].Failed != 2 || cs[0].Ready != 0 {
		t.Fatalf("Counts = %+v, %v", cs, err)
	}

	has(t, logs.String(), `msg="job failed for good"`, "attempts=1", `error="send: address refused"`, `error="stopped by its handler"`)

	// A retry by hand runs user 1's job again, and it succeeds.
	id := recs[0].ID
	if recs[1].LastError == "send: address refused" {
		id = recs[1].ID
	}

	if got, err := st.Revive(ctx, id, ""); got != 1 || err != nil {
		t.Fatalf("Revive = %d, %v", got, err)
	}

	if n, err := q.Workers().Work(ctx, nil); n != 1 || err != nil || runs[1] != 2 {
		t.Fatalf("Work after retry = %d, %v; runs %v", n, err, runs)
	}

	// Each stopped try is a final Failed event.
	app.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(failed) != 2 || !failed[0].Final || !failed[1].Final || failed[0].Kind != "error" || failed[0].Attempt != 1 {
		t.Fatalf("Failed events = %+v", failed)
	}
}

// testStopJob runs StopJob on the database driver.
func (s *suite) testStopJob(t T) {
	stopJob(t, queue.DefaultConfig(), s.migrated(t))
}

// migrated opens a new database with the jobs table, closed when t ends.
func (s *suite) migrated(t T) *db.DB {
	d := s.openDB(t, s.open(t))
	if _, err := db.Migrate(t.Context(), d, s.files); err != nil {
		t.Fatal(err)
	}

	return d
}
