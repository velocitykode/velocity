package queue

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/apptest"
)

// welcome is a job for the tests.
type welcome struct {
	UserID int64 `json:"user_id"`
}

// JobName names it.
func (welcome) JobName() string { return "welcome_mail" }

// named is a job whose name the test sets.
type named struct {
	name string
	Big  string `json:",omitempty"`
}

// unencodable is a job JSON cannot encode.
type unencodable struct {
	Ch chan int
}

// JobName names it.
func (unencodable) JobName() string { return "x" }

// JobName returns its name.
func (n named) JobName() string { return n.name }

// billing is a job that names its own queue.
type billing struct {
	queue string
}

// JobName names it.
func (billing) JobName() string { return "invoice" }

// Queue returns its queue, billing unless the test sets another.
func (b billing) Queue() string { return cmp.Or(b.queue, "billing") }

// TestPushRefuses checks that Push refuses a bad job before any SQL: q is
// nil, so SQL would panic.
func TestPushRefuses(t *testing.T) {
	ctx := t.Context()
	for _, c := range []struct {
		job  Job
		opts []PushOption
		want string
	}{
		{named{name: ""}, nil, `queue: job name "" must be 1 to 64 bytes`},
		{named{name: strings.Repeat("a", 65)}, nil, "must be 1 to 64 bytes"},
		{named{name: "Welcome"}, nil, `queue: job name "Welcome" may hold only a-z, 0-9, _, . and -`},
		{named{name: "a b"}, nil, "may hold only"},
		{welcome{}, []PushOption{Delay(-time.Second)}, "queue: job welcome_mail has Delay -1s, below zero"},
		{unencodable{}, nil, "queue: job x: json: unsupported type: chan int"},
		{named{name: "x", Big: strings.Repeat("b", MaxPayload)}, nil, "queue: job x is 65546 bytes, over MaxPayload 65536"},
		{billing{queue: "Billing"}, nil, `queue: queue name "Billing" may hold only a-z, 0-9, _, . and -`},
	} {
		if err := (&Queue{w: &Workers{}}).Push(ctx, nil, c.job, c.opts...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Push(%q) = %v, want %q", c.job.JobName(), err, c.want)
		}
	}

	if err := checkName("a-z.0_9"); err != nil {
		t.Fatal(err)
	}
}

// TestCheck checks that New refuses each bad setting, at once.
func TestCheck(t *testing.T) {
	if err := check(DefaultConfig()); err != nil {
		t.Fatal(err)
	}

	app := apptest.New(t, nil, apptest.Fields("Queue", Config{Driver: "database", Queues: []string{"ok", ""}}))
	_, err := Open(t.Context(), app)
	for _, field := range []string{"Workers", "Tries", "Poll", "Timeout", "Shutdown", `Queues="" must name queues`} {
		if _, ok := errors.AsType[*config.SettingError](err); !ok || !strings.Contains(err.Error(), field) {
			t.Errorf("New(Config{}) = %v, lacks %s", err, field)
		}
	}

	// Workers, Tries and Timeout have a top too.
	cfg := DefaultConfig()
	cfg.Workers, cfg.Tries, cfg.Timeout = 1024, 100, 24*time.Hour
	if err := check(cfg); err != nil {
		t.Errorf("check at the tops = %v, want nil", err)
	}

	cfg.Workers, cfg.Tries, cfg.Timeout = 1025, 101, 24*time.Hour+time.Second
	err = check(cfg)
	for _, want := range []string{"Workers=1025 must be 1 to 1024", "Tries=101 must be 1 to 100", "Timeout=24h0m1s must be above zero and at most 24h"} {
		if !strings.Contains(fmt.Sprint(err), want) {
			t.Errorf("check over the tops = %v, lacks %q", err, want)
		}
	}
}

// TestFields checks that Open and the commands refuse a Queue field of
// another type, naming it, and the database driver on an app without a
// database.
func TestFields(t *testing.T) {
	ctx := t.Context()
	if _, err := Open(ctx, apptest.New(t, nil, map[string]any{"QueueWorkers": "10"})); !errors.Is(err, config.ErrDeclaration) || !strings.Contains(err.Error(), "field QueueWorkers") {
		t.Errorf("Open with a string QueueWorkers = %v", err)
	}

	// run runs ./shop with args on app, with the queue commands.
	run := func(app *velocity.App, args ...string) error {
		app.Commands(Commands(func(*Workers, *db.DB) {})...)
		old := os.Args
		defer func() { os.Args = old }()
		os.Args = append([]string{"shop"}, args...)

		return app.Run(ctx)
	}

	for _, args := range [][]string{{"queue", "status"}, {"queue", "table"}} {
		if err := run(apptest.New(t, nil, map[string]any{"QueueWorkers": "10"}), args...); !errors.Is(err, config.ErrDeclaration) || !strings.Contains(err.Error(), "field QueueWorkers") {
			t.Errorf("%s with a string QueueWorkers = %v", args, err)
		}
	}

	// The database driver on an app with no database names DB_URL.
	if err := run(apptest.New(t, nil), "queue", "status"); err == nil || !strings.Contains(err.Error(), "needs the app's database: set DB_URL") {
		t.Errorf("queue status with no database = %v", err)
	}
}

// TestBackoff checks the wait after each try: half to all of 30s doubled
// per earlier try, up to 1h.
func TestBackoff(t *testing.T) {
	for attempt, base := range map[int]time.Duration{-5: 30 * time.Second, 0: 30 * time.Second, 1: 30 * time.Second, 2: time.Minute, 7: 32 * time.Minute, 8: time.Hour, 20: time.Hour} {
		for range 50 {
			if w := backoff(attempt); w < base/2 || w >= base {
				t.Fatalf("backoff(%d) = %v, want in [%v, %v)", attempt, w, base/2, base)
			}
		}
	}
}

// TestClipLen checks that the database claim reads MaxPayload+1 of a
// payload, 64*MaxPayload+1 on Postgres.
func TestClipLen(t *testing.T) {
	if maxClaimBytes != fmt.Sprint(64<<20) {
		t.Errorf("maxClaimBytes = %s, want %d", maxClaimBytes, 64<<20)
	}

	if clipLen != fmt.Sprint(MaxPayload+1) || pgClipLen != fmt.Sprint(64*MaxPayload+1) {
		t.Errorf("clipLen, pgClipLen = %s, %s; want %d, %d", clipLen, pgClipLen, MaxPayload+1, 64*MaxPayload+1)
	}
}

// TestCutText checks that a long error is cut on a rune boundary.
func TestCutText(t *testing.T) {
	if got := cutText("héllo", 2); got != "h" {
		t.Fatalf("cutText = %q", got)
	}

	if got := cutText("abc", 3); got != "abc" {
		t.Fatalf("cutText = %q", got)
	}
}

// TestHandle checks Handle's options and each misuse it panics on.
func TestHandle(t *testing.T) {
	w := &Workers{q: &Queue{cfg: DefaultConfig()}, handlers: map[string]*handler{}}
	run := func(context.Context, welcome) error { return nil }
	Handle(w, run, Tries(3), Timeout(time.Hour))
	if h := w.handlers["welcome_mail"]; h.tries != 3 || h.timeout != time.Hour || h.queue != "default" {
		t.Fatalf("handler = %+v", h)
	}

	// The queue comes from On, else from the job's own Queue method.
	Handle(w, func(context.Context, billing) error { return nil })
	if h := w.handlers["invoice"]; h.queue != "billing" {
		t.Fatalf("handler = %+v", h)
	}

	ow := &Workers{q: &Queue{cfg: DefaultConfig()}, handlers: map[string]*handler{}}
	Handle(ow, run, On("mail"))
	Handle(ow, func(context.Context, billing) error { return nil }, On("billing"))
	if ow.handlers["welcome_mail"].queue != "mail" || ow.handlers["invoice"].queue != "billing" {
		t.Fatalf("handlers = %+v", ow.handlers)
	}

	// Push reads the queue from the handler, else from the job.
	q := &Queue{w: ow}
	if got := q.queueOf("welcome_mail", welcome{}); got != "mail" {
		t.Fatalf("queueOf = %q", got)
	}

	if got := (&Queue{w: &Workers{}}).queueOf("invoice", billing{}); got != "billing" {
		t.Fatalf("queueOf = %q", got)
	}

	// The handler decodes the payload, and names one that does not decode.
	if err := w.handlers["welcome_mail"].run(t.Context(), `{"user_id":"x"}`); !strings.HasPrefix(err.Error(), "payload does not decode: ") || errors.Unwrap(err) == nil {
		t.Fatalf("run = %v", err)
	}

	for want, f := range map[string]func(){
		"queue: job welcome_mail already has a handler":        func() { Handle(w, run) },
		"queue: Handle with a nil func for job welcome_mail":   func() { Handle[welcome](&Workers{q: &Queue{cfg: DefaultConfig()}}, nil) },
		`queue: job name "" must be 1 to 64 bytes`:             func() { Handle(w, func(context.Context, named) error { return nil }) },
		"queue: job welcome_mail has Tries 0 and Timeout 1m0s": func() { Handle(&Workers{q: &Queue{cfg: DefaultConfig()}}, run, Tries(0)) },
		"queue: job welcome_mail has Tries 101 and Timeout 1m0s; Tries must be 1 to 100 and Timeout above zero and at most 24h": func() {
			Handle(&Workers{q: &Queue{cfg: DefaultConfig()}}, run, Tries(101))
		},
		"queue: job welcome_mail has Tries 8 and Timeout 24h0m1s": func() {
			Handle(&Workers{q: &Queue{cfg: DefaultConfig()}}, run, Timeout(24*time.Hour+time.Second))
		},
		"queue: Handle after Start for job welcome_mail": func() { Handle(&Workers{q: &Queue{cfg: DefaultConfig()}, started: true}, run) },
		`queue: queue name "Mail" may hold only`:         func() { Handle(&Workers{q: &Queue{cfg: DefaultConfig()}}, run, On("Mail")) },
		`queue: job invoice has On("mail") but its Queue method returns "billing"`: func() {
			Handle(&Workers{q: &Queue{cfg: DefaultConfig()}}, func(context.Context, billing) error { return nil }, On("mail"))
		},
	} {
		func() {
			defer func() {
				if got, _ := recover().(string); !strings.HasPrefix(got, want) {
					t.Errorf("panic %q, want %q", got, want)
				}
			}()

			f()
		}()
	}
}

// TestCloseBeforeStart checks that Close before Start does nothing.
func TestCloseBeforeStart(t *testing.T) {
	w := &Workers{}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	defer func() {
		if recover() == nil {
			t.Fatal("Start after Close did not panic")
		}
	}()

	w.Start(t.Context())
}

// TestWriteTable checks that queue table writes the missing steps after
// the app's last file, and never replaces a file.
func TestWriteTable(t *testing.T) {
	// A folder with the app's files, one of them its own jobs_1 with no
	// engine: the step goes after the last.
	dir := t.TempDir()
	for _, name := range []string{"0001_users.sql", "00006_jobs_1.sql", "00007_posts.postgres.sql", "notes.txt", "x_y.sql"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Mkdir(filepath.Join(dir, "9999_dir.sql"), 0o755); err != nil {
		t.Fatal(err)
	}

	wrote, err := writeTable(dir)
	if err != nil || !slices.Equal(wrote, []string{"00008_jobs_1.postgres.sql", "00008_jobs_1.sqlite.sql"}) {
		t.Fatalf("writeTable = %v, %v", wrote, err)
	}

	b, _ := os.ReadFile(filepath.Join(dir, wrote[1]))
	if !strings.Contains(string(b), "CREATE TABLE jobs") {
		t.Fatalf("sqlite file = %s", b)
	}

	// The step is there now: nothing to write.
	if wrote, err := writeTable(dir); err != nil || len(wrote) != 0 {
		t.Fatalf("second writeTable = %v, %v", wrote, err)
	}

	// A name taken by a folder is not replaced.
	dir = t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "0001_jobs_1.postgres.sql"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := writeTable(dir); !errors.Is(err, os.ErrExist) {
		t.Fatalf("writeTable over a folder = %v", err)
	}

	// A folder that is not there.
	if _, err := writeTable(filepath.Join(dir, "none")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("writeTable(none) = %v", err)
	}
}

// countStore answers Counts and Failed with fixed rows.
type countStore struct {
	Store
	counts []Count
	failed []Record
}

// Counts returns the rows.
func (s countStore) Counts(context.Context) ([]Count, error) { return s.counts, nil }

// Failed returns the failed rows.
func (s countStore) Failed(context.Context, int) ([]Record, error) { return s.failed, nil }

// TestStatus checks that queue status writes a line per queue and name,
// then the failed jobs with their queue.
func TestStatus(t *testing.T) {
	s := countStore{
		counts: []Count{{Queue: "billing", Name: "invoice", Ready: 1}, {Queue: "mail", Name: "welcome_mail", Running: 2, Failed: 1}},
		failed: []Record{{ID: 7, Queue: "mail", Name: "welcome_mail", Attempts: 8, LastError: "boom"}},
	}

	var out strings.Builder
	if err := status(t.Context(), s, &out); err != nil {
		t.Fatal(err)
	}

	want := "QUEUE NAME READY RUNNING FAILED billing invoice 1 0 0 mail welcome_mail 0 2 1 failed, newest first: 7 mail welcome_mail 8 tries \"boom\""
	if got := strings.Join(strings.Fields(out.String()), " "); got != want {
		t.Fatalf("status =\n%s\nwant %s", out.String(), want)
	}
}
