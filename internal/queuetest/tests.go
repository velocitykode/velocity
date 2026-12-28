package queuetest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing/synctest"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/queue"
	"go.vel.build/velocity/trace"
)

// welcome is the suite's job.
type welcome struct {
	UserID int64 `json:"user_id"`
}

// JobName names it.
func (welcome) JobName() string { return "welcome_mail" }

// textID is a job of welcome's name whose payload welcome cannot decode.
type textID struct {
	UserID string `json:"user_id"`
}

// JobName names it as welcome.
func (textID) JobName() string { return "welcome_mail" }

// row is a job's row as the tests read it.
type row struct {
	ID        int64  `db:"id"`
	State     string `db:"state"`
	Attempts  int    `db:"attempts"`
	LastError string `db:"last_error"`
}

// rows returns every job's row, by id.
func rows(t T, d *db.DB) []row {
	t.Helper()
	rs, err := db.Query[row](t.Context(), d, `SELECT id, state, attempts, last_error FROM jobs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}

	return rs
}

// one returns the only job's row.
func one(t T, d *db.DB) row {
	t.Helper()
	rs := rows(t, d)
	if len(rs) != 1 {
		t.Fatalf("%d jobs, want 1: %+v", len(rs), rs)
	}

	return rs[0]
}

// dueIn returns the seconds until the only job is due, on the database's
// clock.
func dueIn(t T, d *db.DB) float64 {
	t.Helper()
	var s []float64
	var err error
	if d.Engine() == db.Postgres {
		s, err = db.Query[float64](t.Context(), d, `SELECT EXTRACT(EPOCH FROM run_at - now())::float8 FROM jobs`)
	} else {
		s, err = db.Query[float64](t.Context(), d, `SELECT (julianday(run_at) - julianday('now')) * 86400.0 FROM jobs`)
	}

	if err != nil || len(s) != 1 {
		t.Fatalf("dueIn = %v, %v", s, err)
	}

	return s[0]
}

// makeDue makes every job due now.
func makeDue(t T, d *db.DB) {
	t.Helper()
	var err error
	if d.Engine() == db.Postgres {
		_, err = db.Exec(t.Context(), d, `UPDATE jobs SET run_at = now() - interval '1 second'`)
	} else {
		_, err = db.Exec(t.Context(), d, `UPDATE jobs SET run_at = strftime('%Y-%m-%d %H:%M:%f', 'now', '-1 seconds')`)
	}

	if err != nil {
		t.Fatal(err)
	}
}

// push pushes welcome jobs for ids, committed.
func push(t T, e *env, ids ...int64) {
	t.Helper()
	err := e.d.Tx(t.Context(), func(tx *db.Tx) error {
		for _, id := range ids {
			if err := e.q.Push(t.Context(), tx, welcome{UserID: id}); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// rename renames the jobs table from one name to another.
func rename(t T, d *db.DB, off bool) {
	t.Helper()
	var err error
	if off {
		_, err = db.Exec(context.Background(), d, `ALTER TABLE jobs RENAME TO jobs_off`)
	} else {
		_, err = db.Exec(context.Background(), d, `ALTER TABLE jobs_off RENAME TO jobs`)
	}

	if err != nil {
		t.Fatal(err)
	}
}

// freer returns a func that closes ch once, and runs it when t ends, so a
// job still waiting on ch after a failed check lets Close return.
func freer(t T, ch chan struct{}) func() {
	free := sync.OnceFunc(func() { close(ch) })
	t.Cleanup(free)

	return free
}

// listen adds after listeners for the queue events to e's app, and
// returns what they saw once the app closes.
type seen struct {
	mu     sync.Mutex
	pushed []queue.Pushed
	done   []queue.Done
	failed []queue.Failed
}

// listen records e's queue events into a seen.
func listen(e *env) *seen {
	s := &seen{}
	e.app.Events(
		event.After(func(_ context.Context, ev queue.Pushed) { s.mu.Lock(); s.pushed = append(s.pushed, ev); s.mu.Unlock() }),
		event.After(func(_ context.Context, ev queue.Done) { s.mu.Lock(); s.done = append(s.done, ev); s.mu.Unlock() }),
		event.After(func(_ context.Context, ev queue.Failed) { s.mu.Lock(); s.failed = append(s.failed, ev); s.mu.Unlock() }),
	)

	return s
}

// testPushWork checks that a committed job runs once, with its payload,
// and leaves the table with its events.
func (s *suite) testPushWork(t T) {
	e := s.setup(t, queue.DefaultConfig())
	ev := listen(e)
	var got []int64
	queue.Handle(e.w, func(_ context.Context, j welcome) error {
		got = append(got, j.UserID)
		return nil
	})

	push(t, e, 7)
	n, err := e.w.Work(t.Context(), e.d)
	if err != nil || n != 1 || !slices.Equal(got, []int64{7}) || len(rows(t, e.d)) != 0 {
		t.Fatalf("Work = %d, %v; ran %v, %d left", n, err, got, len(rows(t, e.d)))
	}

	// Nothing is due now.
	if n, err := e.w.Work(t.Context(), e.d); n != 0 || err != nil {
		t.Fatalf("second Work = %d, %v", n, err)
	}

	e.app.Close()
	if len(ev.pushed) != 1 || ev.pushed[0] != (queue.Pushed{Queue: "default", Name: "welcome_mail"}) || len(ev.done) != 1 || ev.done[0].Queue != "default" || ev.done[0].Attempt != 1 || ev.done[0].ID == 0 || ev.done[0].Duration <= 0 {
		t.Fatalf("events = %+v", ev)
	}
}

// testRollback checks that a job pushed in a transaction that rolled back
// never runs.
func (s *suite) testRollback(t T) {
	e := s.setup(t, queue.DefaultConfig())
	queue.Handle(e.w, func(context.Context, welcome) error {
		t.Error("a rolled back job ran")
		return nil
	})

	stop := errors.New("stop")
	err := e.d.Tx(t.Context(), func(tx *db.Tx) error {
		if err := e.q.Push(t.Context(), tx, welcome{UserID: 1}); err != nil {
			return err
		}

		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}

	if n, err := e.w.Work(t.Context(), e.d); n != 0 || err != nil || len(rows(t, e.d)) != 0 {
		t.Fatalf("Work = %d, %v", n, err)
	}
}

// testRetry checks that a failed try waits 15s to 30s on the database's
// clock, that the last try keeps the job as failed, and that queue retry
// runs it again.
func (s *suite) testRetry(t T) {
	e := s.setup(t, queue.DefaultConfig())
	ev := listen(e)
	boom := errors.New("boom")
	var fail atomic.Bool
	fail.Store(true)
	queue.Handle(e.w, func(context.Context, welcome) error {
		if fail.Load() {
			return boom
		}

		return nil
	}, queue.Tries(2))

	// The first try fails and waits.
	push(t, e, 1)
	if n, err := e.w.Work(t.Context(), e.d); n != 1 || !errors.Is(err, boom) || !strings.Contains(err.Error(), "queue: job welcome_mail ") {
		t.Fatalf("Work = %d, %v", n, err)
	}

	if r := one(t, e.d); r.State != "ready" || r.Attempts != 1 || r.LastError != "boom" {
		t.Fatalf("row = %+v", r)
	}

	if d := dueIn(t, e.d); d < 14 || d > 31 {
		t.Fatalf("due in %vs, want 15s to 30s", d)
	}

	has(t, e.logs.String(), "level=WARN", `msg="job failed"`, "job=welcome_mail", "attempt=1", "retry_in=", "error=boom")

	// The last try keeps it as failed.
	makeDue(t, e.d)
	if _, err := e.w.Work(t.Context(), e.d); !errors.Is(err, boom) {
		t.Fatal(err)
	}

	r := one(t, e.d)
	if r.State != "failed" || r.Attempts != 2 {
		t.Fatalf("row = %+v", r)
	}

	has(t, e.logs.String(), "level=ERROR", `msg="job failed for good"`, "attempts=2")

	// queue retry sets it ready, its tries reset, and it runs.
	if _, err := command(t, e.url, nil, "queue", "retry", fmt.Sprint(r.ID)); err != nil {
		t.Fatal(err)
	}

	if r := one(t, e.d); r.State != "ready" || r.Attempts != 0 || r.LastError != "" {
		t.Fatalf("retried row = %+v", r)
	}

	fail.Store(false)
	if n, err := e.w.Work(t.Context(), e.d); n != 1 || err != nil || len(rows(t, e.d)) != 0 {
		t.Fatalf("Work after retry = %d, %v", n, err)
	}

	e.app.Close()
	if len(ev.failed) != 2 || ev.failed[0].Final || !ev.failed[1].Final || ev.failed[1].Attempt != 2 || ev.failed[0].Kind != "error" || ev.failed[0].Queue != "default" {
		t.Fatalf("failed events = %+v", ev.failed)
	}
}

// testPanic checks that a panic is a failed try logged at ERROR with its
// value cut at 2 KiB, its stack kept for the debug level, and the worker
// goes on.
func (s *suite) testPanic(t T) {
	e := s.setup(t, queue.DefaultConfig())
	ev := listen(e)
	long := strings.Repeat("x", 3<<10)
	queue.Handle(e.w, func(context.Context, welcome) error { panic("boom" + long) }, queue.Tries(2))

	push(t, e, 1)
	if _, err := e.w.Work(t.Context(), e.d); err == nil || !strings.Contains(err.Error(), "panic: boom") {
		t.Fatal(err)
	}

	// The log cuts the error and the panic value at 2 KiB, and keeps the
	// stack for the debug level.
	has(t, e.logs.String(), "level=ERROR", `msg="job failed"`, "panic=boom")
	if logs := e.logs.String(); strings.Contains(logs, "stack=") || strings.Contains(logs, long[:2<<10]) {
		t.Errorf("logs hold the stack or more than 2 KiB of the panic:\n%.300s", logs)
	}
	makeDue(t, e.d)
	e.w.Work(t.Context(), e.d)
	has(t, e.logs.String(), `msg="job failed for good"`)
	state := one(t, e.d).State
	e.app.Close()
	if len(ev.failed) != 2 || ev.failed[0].Kind != "panic" || state != "failed" {
		t.Fatalf("failed events = %+v", ev.failed)
	}
}

// testTimeout checks that a try is cut at its Timeout.
func (s *suite) testTimeout(t T) {
	e := s.setup(t, queue.DefaultConfig())
	ev := listen(e)
	queue.Handle(e.w, func(ctx context.Context, _ welcome) error {
		<-ctx.Done()
		return ctx.Err()
	}, queue.Timeout(20*time.Millisecond), queue.Tries(1))

	push(t, e, 1)
	if _, err := e.w.Work(t.Context(), e.d); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}

	e.app.Close()
	if len(ev.failed) != 1 || ev.failed[0].Kind != "timeout" || !ev.failed[0].Final {
		t.Fatalf("failed events = %+v", ev.failed)
	}
}

// testDecode checks that a payload that no longer decodes fails at once,
// with no retry.
func (s *suite) testDecode(t T) {
	e := s.setup(t, queue.DefaultConfig())
	queue.Handle(e.w, func(context.Context, welcome) error {
		t.Error("ran a job that does not decode")
		return nil
	})

	if err := e.q.Push(t.Context(), e.d, textID{UserID: "x"}); err != nil {
		t.Fatal(err)
	}

	e.w.Work(t.Context(), e.d)
	if r := one(t, e.d); r.State != "failed" || r.Attempts != 1 || !strings.HasPrefix(r.LastError, "payload does not decode") {
		t.Fatalf("row = %+v", r)
	}
}

// testStopped checks that a job whose every try stopped its worker is kept
// as failed at the next claim, without running.
func (s *suite) testStopped(t T) {
	e := s.setup(t, queue.DefaultConfig())
	queue.Handle(e.w, func(context.Context, welcome) error {
		t.Error("ran a job past its tries")
		return nil
	}, queue.Tries(3))

	// Three claims whose workers died: running, past its lease.
	push(t, e, 1)
	if _, err := db.Exec(t.Context(), e.d, `UPDATE jobs SET state = 'running', attempts = 3`); err != nil {
		t.Fatal(err)
	}

	makeDue(t, e.d)
	if _, err := e.w.Work(t.Context(), e.d); err == nil || !strings.Contains(err.Error(), "worker stopped during the job") {
		t.Fatal(err)
	}

	if r := one(t, e.d); r.State != "failed" || r.LastError != "worker stopped during the job" {
		t.Fatalf("row = %+v", r)
	}
}

// testFence checks that a try whose job was claimed again writes nothing
// and says so.
func (s *suite) testFence(t T) {
	e := s.setup(t, queue.DefaultConfig())
	queue.Handle(e.w, func(ctx context.Context, _ welcome) error {
		_, err := db.Exec(ctx, e.d, `UPDATE jobs SET attempts = attempts + 1`)
		return err
	})

	push(t, e, 1)
	if _, err := e.w.Work(t.Context(), e.d); err != nil {
		t.Fatal(err)
	}

	if r := one(t, e.d); r.State != "running" || r.Attempts != 2 {
		t.Fatalf("row = %+v", r)
	}

	has(t, e.logs.String(), "claimed again after its lease ended")
}

// testDBError checks that an end the database cannot record is logged and
// returned, and that a claim it refuses stops Work.
func (s *suite) testDBError(t T) {
	e := s.setup(t, queue.DefaultConfig())
	queue.Handle(e.w, func(ctx context.Context, _ welcome) error {
		rename(t, e.d, true)
		return nil
	})

	push(t, e, 1)
	if _, err := e.w.Work(t.Context(), e.d); err == nil {
		t.Fatal("Work recorded into a table that is gone")
	}

	has(t, e.logs.String(), `msg="queue: job end not recorded"`)
}

// testDelay checks that Delay counts on the database's clock.
func (s *suite) testDelay(t T) {
	e := s.setup(t, queue.DefaultConfig())
	queue.Handle(e.w, func(context.Context, welcome) error { return nil })
	if err := e.q.Push(t.Context(), e.d, welcome{}, queue.Delay(time.Hour)); err != nil {
		t.Fatal(err)
	}

	if n, _ := e.w.Work(t.Context(), e.d); n != 0 {
		t.Fatal("a delayed job ran")
	}

	if d := dueIn(t, e.d); d < 3590 || d > 3601 {
		t.Fatalf("due in %vs, want 1h", d)
	}
}

// testNew checks that Open refuses the database driver without a database.
func (s *suite) testNew(t T) {
	if _, err := queue.Open(t.Context(), &velocity.App{}); err == nil || !strings.Contains(err.Error(), "needs the app's database: set DB_URL") {
		t.Fatal(err)
	}
}

// testPushNoTable checks that a push the database refuses names the job.
func (s *suite) testPushNoTable(t T) {
	e := s.setup(t, queue.DefaultConfig())
	rename(t, e.d, true)
	if err := e.q.Push(t.Context(), nil, welcome{}); err == nil || !strings.HasPrefix(err.Error(), "queue: push welcome_mail: ") {
		t.Fatal(err)
	}
}

// spans keeps the spans an app's tracer sends.
type spans struct {
	mu  sync.Mutex
	all []trace.SpanData
}

// Export keeps a copy of got.
func (s *spans) Export(_ context.Context, got []trace.SpanData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = append(s.all, got...)

	return nil
}

// testTrace checks that a try is a Consumer root under its push's Producer
// span, in the pushing request's trace.
func (s *suite) testTrace(t T) {
	ctx := t.Context()
	url := s.open(t)
	d := s.openDB(t, url)
	if _, err := db.Migrate(ctx, d, s.files); err != nil {
		t.Fatal(err)
	}

	cfg := struct {
		LogStack      []string
		CacheDriver   string
		StorageDriver string
		StorageDir    string
		TraceSend     []string
	}{[]string{"stderr"}, "memory", "local", t.TempDir(), []string{"all"}}

	app, err := velocity.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	sent := &spans{}
	app.Trace(sent)
	app.DB = d
	q, err := queue.Open(ctx, app)
	if err != nil {
		t.Fatal(err)
	}

	w := q.Workers()
	queue.Handle(w, func(ctx context.Context, _ welcome) error {
		_, err := db.Exec(ctx, d, `SELECT 1`)
		return err
	})

	// A request pushes; the try runs later.
	rctx, root := probe.Begin(ctx, probe.AppSource(app), probe.Request, "", "")
	root.Request("POST", "/signup", "rid")
	if err := q.Push(rctx, d, welcome{UserID: 1}); err != nil {
		t.Fatal(err)
	}

	root.End("POST /signup", 201, probe.CodeOf(nil))
	if _, err := w.Work(ctx, d); err != nil {
		t.Fatal(err)
	}

	app.Close()

	// The try's root is a child of the push span.
	var pushSpan, job trace.SpanData
	for _, sd := range sent.all {
		switch sd.Name {
		case "push welcome_mail":
			pushSpan = sd
		case "job welcome_mail":
			job = sd
		}
	}

	if pushSpan.Kind != trace.Producer || job.Kind != trace.Consumer || job.TraceID != pushSpan.TraceID || job.Parent != pushSpan.SpanID {
		t.Fatalf("push = %+v\njob = %+v", pushSpan, job)
	}
}

// testCommands checks queue status, retry, drop, table and work through
// ./shop.
func (s *suite) testCommands(t T) {
	e := s.setup(t, queue.DefaultConfig())
	queue.Handle(e.w, func(context.Context, welcome) error { return errors.New("boom") }, queue.Tries(1))
	run := func(args ...string) error {
		t.Helper()
		_, err := command(t, e.url, nil, args...)

		return err
	}

	// status on an empty table, then with a failed and a ready job.
	if err := run("queue", "status"); err != nil {
		t.Fatal(err)
	}

	push(t, e, 1)
	if err := run("queue", "status"); err != nil {
		t.Fatal(err)
	}

	e.w.Work(t.Context(), e.d)
	push(t, e, 2)
	if err := run("queue", "status"); err != nil {
		t.Fatal(err)
	}

	failedID := rows(t, e.d)[0].ID

	// retry and drop refuse bad usage and jobs that are not failed.
	for _, args := range [][]string{{"retry"}, {"retry", "1", "--all"}, {"retry", "x"}, {"drop", "0"}} {
		if err := run(append([]string{"queue"}, args...)...); !errors.Is(err, velocity.ErrUsage) {
			t.Errorf("queue %v = %v, want a usage error", args, err)
		}
	}

	for _, args := range [][]string{{"retry", "999"}, {"drop", "999"}} {
		if err := run(append([]string{"queue"}, args...)...); err == nil || !strings.Contains(err.Error(), "queue: no failed job 999") {
			t.Errorf("queue %v = %v", args, err)
		}
	}

	// retry --all of another name sets none; of this name, the failed one.
	if err := run("queue", "retry", "--all", "--name", "other"); err != nil || rows(t, e.d)[0].State != "failed" {
		t.Fatalf("retry --all --name other = %v", err)
	}

	if err := run("queue", "retry", "--all", "--name", "welcome_mail"); err != nil || rows(t, e.d)[0].State != "ready" {
		t.Fatalf("retry --all = %v", err)
	}

	// drop deletes a failed job.
	e.w.Work(t.Context(), e.d)
	if err := run("queue", "drop", fmt.Sprint(failedID)); err != nil || len(rows(t, e.d)) != 1 {
		t.Fatalf("drop = %v, %d left", err, len(rows(t, e.d)))
	}

	// table writes nothing more into a folder that has the step, and
	// fails on one that is not there.
	dir := t.TempDir()
	if err := run("queue", "table", "--dir", dir); err != nil {
		t.Fatal(err)
	}

	if err := run("queue", "table", "--dir", dir); err != nil {
		t.Fatal(err)
	}

	if err := run("queue", "table", "--dir", dir+"/none"); err == nil {
		t.Fatal("queue table wrote into a folder that is not there")
	}

	// work --once runs the due job and fails with its try.
	ok := func(w *queue.Workers, _ *db.DB) {
		queue.Handle(w, func(context.Context, welcome) error { return nil })
	}

	if err := run("queue", "retry", "--all"); err != nil {
		t.Fatal(err)
	}

	if _, err := command(t, e.url, ok, "queue", "work", "--once"); err != nil || len(rows(t, e.d)) != 0 {
		t.Fatalf("work --once = %v, %d left", err, len(rows(t, e.d)))
	}

	push(t, e, 3)
	bad := func(w *queue.Workers, _ *db.DB) {
		queue.Handle(w, func(context.Context, welcome) error { return errors.New("boom") })
	}

	if _, err := command(t, e.url, bad, "queue", "work", "--once"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("failing work --once = %v", err)
	}

	// work runs until its context ends.
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := commandCtx(ctx, t, e.url, ok, "queue", "work"); err != nil {
		t.Fatalf("work = %v", err)
	}

	// Each command fails on a database without the table, or one it
	// cannot open.
	bare := s.open(t)
	for _, args := range [][]string{{"work"}, {"status"}, {"retry", "5"}, {"drop", "5"}} {
		if _, err := command(t, bare, nil, append([]string{"queue"}, args...)...); err == nil {
			t.Errorf("queue %v on a database without the table = nil", args)
		}
	}
}

// testWorkers checks that Start runs at most Workers jobs at once, and
// claims the next as soon as one ends.
func (s *suite) testWorkers(t T) {
	t.Bubble(func(t T) {
		cfg := queue.DefaultConfig()
		cfg.Workers = 2
		e := s.setup(t, cfg)
		release := make(chan struct{})
		free := freer(t, release)
		var ran atomic.Int32
		queue.Handle(e.w, func(context.Context, welcome) error {
			ran.Add(1)
			<-release
			return nil
		})

		push(t, e, 1, 2, 3)
		e.w.Start(t.Context())
		synctest.Wait()
		if ran.Load() != 2 {
			t.Fatalf("%d ran at once, want 2", ran.Load())
		}

		// One ends: the third starts without waiting for Poll.
		release <- struct{}{}
		synctest.Wait()
		if ran.Load() != 3 {
			t.Fatalf("%d ran, want 3", ran.Load())
		}

		// End the last two one by one, so the store's calls keep one order.
		release <- struct{}{}
		synctest.Wait()
		free()
		synctest.Wait()
		if err := e.w.Close(); err != nil || len(rows(t, e.d)) != 0 {
			t.Fatalf("Close = %v, %d left", err, len(rows(t, e.d)))
		}
	})
}

// testShutdown checks Close: it waits for a running job, cuts one still
// running at Shutdown and puts it back, and gives up a second later on one
// that ignores its context.
func (s *suite) testShutdown(t T) {
	t.Bubble(func(t T) {
		cfg := queue.DefaultConfig()

		// A job that ends within Shutdown is waited for.
		e := s.setup(t, cfg)
		queue.Handle(e.w, func(context.Context, welcome) error {
			time.Sleep(5 * time.Second)
			return nil
		})

		push(t, e, 1)
		e.w.Start(t.Context())
		synctest.Wait()
		start := time.Now()
		if err := e.w.Close(); err != nil || time.Since(start) != 5*time.Second || len(rows(t, e.d)) != 0 {
			t.Fatalf("Close = %v after %v", err, time.Since(start))
		}

		// A job still running at Shutdown is cut and put back, uncounted.
		e = s.setup(t, cfg)
		queue.Handle(e.w, func(ctx context.Context, _ welcome) error {
			<-ctx.Done()
			return ctx.Err()
		})

		push(t, e, 1)
		e.w.Start(t.Context())
		synctest.Wait()
		start = time.Now()
		e.w.Close()
		if took := time.Since(start); took != cfg.Shutdown {
			t.Fatalf("Close took %v", took)
		}

		if r := one(t, e.d); r.State != "ready" || r.Attempts != 0 {
			t.Fatalf("row = %+v", r)
		}

		has(t, e.logs.String(), `msg="job put back at shutdown"`)

		// A job that ignores its context holds Close a second more.
		e = s.setup(t, cfg)
		hold := make(chan struct{})
		free := freer(t, hold)
		queue.Handle(e.w, func(context.Context, welcome) error {
			<-hold
			return nil
		})

		push(t, e, 1)
		e.w.Start(t.Context())
		synctest.Wait()
		start = time.Now()
		e.w.Close()
		if took := time.Since(start); took != cfg.Shutdown+time.Second {
			t.Fatalf("Close took %v", took)
		}

		has(t, e.logs.String(), `msg="queue: jobs still running at close" count=1`)
		free()
		synctest.Wait()
		if err := e.w.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// testDown checks that claims the database refuses are said once, tried
// again after 1s, 2s and 4s, and that the way back is said once.
func (s *suite) testDown(t T) {
	t.Bubble(func(t T) {
		e := s.setup(t, queue.DefaultConfig())
		var fails atomic.Int32
		e.app.Events(event.After(func(_ context.Context, ev db.StatementFailed) {
			if strings.HasPrefix(ev.SQL, "UPDATE jobs") {
				fails.Add(1)
			}
		}))
		queue.Handle(e.w, func(context.Context, welcome) error { return nil })

		// The first claim finds nothing; then the table goes.
		ctx, cancel := context.WithCancel(t.Context())
		e.w.Start(ctx)
		synctest.Wait()
		rename(t, e.d, true)

		// The next poll fails, then 1s, 2s and 4s later. Events arrive
		// within the bus's 20ms.
		time.Sleep(time.Second)
		synctest.Wait()
		time.Sleep(7*time.Second + 50*time.Millisecond)
		synctest.Wait()
		if n := fails.Load(); n != 4 {
			t.Fatalf("%d failed claims in 7s, want 4", n)
		}

		// Back: one line, then the polls go on.
		rename(t, e.d, false)
		time.Sleep(8 * time.Second)
		synctest.Wait()
		logs := e.logs.String()
		if strings.Count(logs, `msg="queue: store unreachable"`) != 1 || strings.Count(logs, `msg="queue: store back"`) != 1 {
			t.Fatalf("log:\n%s", logs)
		}

		// Down again; ctx ends while the loop waits.
		rename(t, e.d, true)
		time.Sleep(time.Second)
		synctest.Wait()
		cancel()
		synctest.Wait()
		e.w.Close()
		e.app.Close()
	})
}

// testStop checks that the loop stops claiming when Start's context ends,
// even while every worker is busy, and that Close still waits for the job.
func (s *suite) testStop(t T) {
	t.Bubble(func(t T) {
		cfg := queue.DefaultConfig()
		cfg.Workers = 1
		e := s.setup(t, cfg)
		release := make(chan struct{})
		free := freer(t, release)
		var ran atomic.Int32
		queue.Handle(e.w, func(context.Context, welcome) error {
			ran.Add(1)
			<-release
			return nil
		})

		push(t, e, 1)
		ctx, cancel := context.WithCancel(t.Context())
		e.w.Start(ctx)
		synctest.Wait()
		cancel()
		synctest.Wait()

		// A job pushed now is not claimed.
		push(t, e, 2)
		free()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if ran.Load() != 1 {
			t.Fatalf("%d ran after Start's context ended", ran.Load())
		}

		e.w.Close()
	})
}

// testStartTwice checks that Start panics a second time, and Close twice
// returns nil.
func (s *suite) testStartTwice(t T) {
	t.Bubble(func(t T) {
		e := s.setup(t, queue.DefaultConfig())
		e.w.Start(t.Context())
		func() {
			defer func() {
				if recover() == nil {
					t.Error("a second Start did not panic")
				}
			}()

			e.w.Start(t.Context())
		}()

		if err := errors.Join(e.w.Close(), e.w.Close()); err != nil {
			t.Fatal(err)
		}
	})
}

// testConcurrent checks that two processes' workers on one table run each
// job exactly once.
func (s *suite) testConcurrent(t T) {
	cfg := queue.DefaultConfig()
	cfg.Workers, cfg.Poll = 4, 10*time.Millisecond
	e := s.setup(t, cfg)
	oq, err := queue.Open(t.Context(), appOn(t, e.app.Log, cfg, s.openDB(t, e.url)))
	if err != nil {
		t.Fatal(err)
	}

	other := oq.Workers()

	var mu sync.Mutex
	runs := map[int64]int{}
	for _, w := range []*queue.Workers{e.w, other} {
		queue.Handle(w, func(_ context.Context, j welcome) error {
			mu.Lock()
			runs[j.UserID]++
			mu.Unlock()

			return nil
		})
	}

	ids := make([]int64, 100)
	for i := range ids {
		ids[i] = int64(i + 1)
	}

	push(t, e, ids...)
	e.w.Start(t.Context())
	other.Start(t.Context())
	deadline := time.Now().Add(30 * time.Second)
	for len(rows(t, e.d)) > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	if err := errors.Join(e.w.Close(), other.Close()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, id := range ids {
		if runs[id] != 1 {
			t.Fatalf("job %d ran %d times", id, runs[id])
		}
	}
}

// invoice is a job that names its own queue, pushed with no handler for it.
type invoice struct {
	ID int64 `json:"id"`
}

// JobName names it.
func (invoice) JobName() string { return "invoice" }

// Queue puts it on billing.
func (invoice) Queue() string { return "billing" }

// testQueues checks that Push stores each job's queue, and that workers
// and queue work --queue claim from the queues chosen only.
func (s *suite) testQueues(t T) {
	e := s.setup(t, queue.DefaultConfig())
	queue.Handle(e.w, func(context.Context, welcome) error { return nil }, queue.On("mail"))
	ctx := t.Context()

	// Push reads the queue from the handler, else from the job.
	push(t, e, 1)
	if err := e.q.Push(ctx, e.d, invoice{ID: 1}); err != nil {
		t.Fatal(err)
	}

	type queued struct {
		Queue string `db:"queue"`
		Name  string `db:"name"`
	}

	got, err := db.Query[queued](ctx, e.d, `SELECT queue, name FROM jobs ORDER BY id`)
	if err != nil || fmt.Sprint(got) != "[{mail welcome_mail} {billing invoice}]" {
		t.Fatalf("queues = %v, %v", got, err)
	}

	// work --queue runs the jobs of those queues only.
	both := func(w *queue.Workers, _ *db.DB) {
		queue.Handle(w, func(context.Context, welcome) error { return nil }, queue.On("mail"))
		queue.Handle(w, func(context.Context, invoice) error { return nil })
	}

	_, err = command(t, e.url, both, "queue", "work", "--once", "--queue", "billing, other")
	if left := rows(t, e.d); err != nil || len(left) != 1 {
		t.Fatalf("work --queue billing = %v, %d left", err, len(left))
	}

	if _, err := command(t, e.url, both, "queue", "work", "--once", "--queue", "Bad"); err == nil || !strings.Contains(err.Error(), "Queues") {
		t.Fatalf("work --queue Bad = %v", err)
	}

	// In-process workers take Config.Queues; without it, every queue their
	// handlers put jobs on.
	cfg := queue.DefaultConfig()
	cfg.Queues = []string{"other"}
	other, err := queue.Open(ctx, appOn(t, e.app.Log, cfg, e.d))
	if err != nil {
		t.Fatal(err)
	}

	defer other.Close()
	queue.Handle(other.Workers(), func(context.Context, welcome) error { return nil }, queue.On("mail"))
	if n, err := other.Workers().Work(ctx, nil); n != 0 || err != nil {
		t.Fatalf("Work on other = %d, %v", n, err)
	}

	if n, err := e.w.Work(ctx, nil); n != 1 || err != nil {
		t.Fatalf("Work = %d, %v", n, err)
	}
}

// testTableClash checks that queue table refuses a database whose jobs
// table the app made itself, and writes for one the queue made.
func (s *suite) testTableClash(t T) {
	// The app's own jobs table: refused, nothing written.
	url := s.open(t)
	d := s.openDB(t, url)
	if _, err := db.Exec(t.Context(), d, `CREATE TABLE jobs (id INTEGER PRIMARY KEY, title TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	_, err := command(t, url, nil, "queue", "table", "--dir", dir)
	if err == nil || !strings.HasPrefix(err.Error(), "queue table: this database already has a table named jobs that the queue did not make") {
		t.Fatalf("queue table on the app's jobs table = %v", err)
	}

	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Fatalf("queue table wrote %d files", len(files))
	}

	// The queue's own table, and none at all: written.
	e := s.setup(t, queue.DefaultConfig())
	for _, url := range []string{e.url, s.open(t)} {
		if _, err := command(t, url, nil, "queue", "table", "--dir", t.TempDir()); err != nil {
			t.Fatalf("queue table = %v", err)
		}
	}
}

// testPlantedRow checks that a row written to the jobs table far over
// MaxPayload is kept as failed at once, naming the cap, and the job beside
// it runs.
func (s *suite) testPlantedRow(t T) {
	e := s.setup(t, queue.DefaultConfig())
	ran := 0
	queue.Handle(e.w, func(context.Context, welcome) error {
		ran++
		return nil
	})

	big := `{"user_id":1,"pad":"` + strings.Repeat("x", 5<<20) + `"}`
	if _, err := db.Exec(t.Context(), e.d, `INSERT INTO jobs (name, payload) VALUES ('welcome_mail', $1)`, big); err != nil {
		t.Fatal(err)
	}

	push(t, e, 2)
	n, err := e.w.Work(t.Context(), e.d)
	want := "bytes as the store gave it, over MaxPayload: unexpected end of JSON input"
	if n != 2 || err == nil || !strings.Contains(err.Error(), want) || ran != 1 {
		t.Errorf("Work = %d, %v, ran %d; want 2, the cap named, 1", n, err, ran)
	}

	if rs := rows(t, e.d); len(rs) != 1 || rs[0].State != "failed" || !strings.HasPrefix(rs[0].LastError, "payload does not decode: ") || !strings.HasSuffix(rs[0].LastError, want) {
		t.Errorf("rows = %+v, want the planted job failed", rs)
	}
}

// ints is a job of small numbers, which Postgres's jsonb gives back with a
// space after each comma.
type ints struct {
	N []int `json:"n"`
}

// JobName names the job.
func (ints) JobName() string { return "ints" }

// floats is a job of numbers jsonb gives back in full, each 1e+308 as 309
// digits.
type floats struct {
	F []float64 `json:"f"`
}

// JobName names the job.
func (floats) JobName() string { return "floats" }

// testNearCap checks that jobs just under MaxPayload run, though the
// database may give their JSON back far longer than Push measured it: a
// space after each comma, and each number in full.
func (s *suite) testNearCap(t T) {
	e := s.setup(t, queue.DefaultConfig())
	ran := 0
	queue.Handle(e.w, func(_ context.Context, j ints) error {
		ran += len(j.N)
		return nil
	})

	queue.Handle(e.w, func(_ context.Context, j floats) error {
		ran += len(j.F)
		return nil
	})

	is := ints{N: make([]int, (queue.MaxPayload-len(`{"n":[]}`))/2)}
	fs := floats{F: make([]float64, (queue.MaxPayload-len(`{"f":[]}`))/len("1e+308,"))}
	for i := range fs.F {
		fs.F[i] = 1e308
	}

	for _, job := range []queue.Job{is, fs} {
		if err := e.q.Push(t.Context(), e.d, job); err != nil {
			t.Fatal(err)
		}
	}

	if n, err := e.w.Work(t.Context(), e.d); n != 2 || err != nil || ran != len(is.N)+len(fs.F) {
		t.Errorf("Work = %d, %v, ran %d numbers; want 2, nil, %d", n, err, ran, len(is.N)+len(fs.F))
	}
}
