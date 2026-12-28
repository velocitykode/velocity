// Package queuetest is the suite package queue passes on both db engines.
// Only the drivers' tests import it.
package queuetest

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	velocity "go.vel.build/velocity"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/dbhook"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/queue"
	_ "go.vel.build/velocity/storage/local"
)

// newLog makes the suite's loggers; the suite's own tests replace it.
var newLog = log.NewWriter

// Open returns the URL of a new, empty database for one test.
type Open func(t testing.TB) string

// T is the part of *testing.T the suite uses, so the suite's own tests can
// record its failures.
type T interface {
	testing.TB

	// Bubble runs f in a synctest bubble, on a T of its own.
	Bubble(f func(t T))
}

// Run runs the suite, each test as a subtest, on the databases open names.
// Its tests change os.Args, so none runs in parallel.
func Run(t *testing.T, open Open) {
	s := newSuite(t, open)
	for name, test := range s.tests() {
		t.Run(name, func(t *testing.T) { test(tt{t}) })
	}

	// The store suite runs subtests of its own.
	t.Run("Stores", s.testStores)
}

// Tests returns the suite's tests by name, on the databases open names, all
// but Stores, which runs subtests of its own.
func Tests(t testing.TB, open Open) map[string]func(t T) {
	return newSuite(t, open).tests()
}

// tests returns the suite's tests by name, but Stores.
func (s *suite) tests() map[string]func(t T) {
	return map[string]func(t T){
		"PushWork":      s.testPushWork,
		"Rollback":      s.testRollback,
		"Retry":         s.testRetry,
		"Panic":         s.testPanic,
		"Timeout":       s.testTimeout,
		"Decode":        s.testDecode,
		"Stopped":       s.testStopped,
		"Fence":         s.testFence,
		"DBError":       s.testDBError,
		"Delay":         s.testDelay,
		"New":           s.testNew,
		"Trace":         s.testTrace,
		"Commands":      s.testCommands,
		"Workers":       s.testWorkers,
		"Shutdown":      s.testShutdown,
		"Down":          s.testDown,
		"Stop":          s.testStop,
		"StartTwice":    s.testStartTwice,
		"Concurrent":    s.testConcurrent,
		"PushNoTable":   s.testPushNoTable,
		"AfterCommit":   s.testAfterCommit,
		"Lost":          s.testLost,
		"OtherCommands": func(t T) { s.testOtherCommands(t) },
		"Queues":        s.testQueues,
		"TableClash":    s.testTableClash,
		"PlantedRow":    s.testPlantedRow,
		"NearCap":       s.testNearCap,
		"ClaimBytes":    s.testClaimBytes,
		"StopJob":       s.testStopJob,
	}
}

// tt is a *testing.T as a T.
type tt struct{ *testing.T }

// Bubble runs f in a synctest bubble.
func (t tt) Bubble(f func(t T)) {
	synctest.Test(t.T, func(t *testing.T) { f(tt{t}) })
}

// newSuite writes the table's migration files once, through queue table,
// for the tests to migrate each database with.
func newSuite(t testing.TB, open Open) *suite {
	dir := t.TempDir()
	if _, err := command(t, "", nil, "queue", "table", "--dir", dir); err != nil {
		t.Fatal(err)
	}

	return &suite{open: open, files: os.DirFS(dir)}
}

// suite holds what each test opens its database with.
type suite struct {
	// open names a new database.
	open Open
	// files are the table's migration files.
	files fs.FS
}

// buffer is a log destination many goroutines write to.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// Write adds p.
func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.b.Write(p)
}

// String returns what was written.
func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.b.String()
}

// env is one test's database, app and workers.
type env struct {
	// url names the database; d is it open.
	url string
	d   *db.DB
	// app logs to logs.
	app  *velocity.App
	logs *buffer
	// q is the queue on d, and w its workers.
	q *queue.Queue
	w *queue.Workers
}

// setup opens a new database with the jobs table and workers on cfg.
func (s *suite) setup(t testing.TB, cfg queue.Config) *env {
	t.Helper()

	// The logger first, so one that cannot be made fails before a database
	// opens.
	logs := &buffer{}
	l, err := newLog(log.DefaultConfig(), logs)
	if err != nil {
		t.Fatal(err)
	}

	// The database, with the jobs table.
	e := &env{url: s.open(t), logs: logs}
	e.d = s.openDB(t, e.url)
	if _, err := db.Migrate(t.Context(), e.d, s.files); err != nil {
		t.Fatal(err)
	}

	e.app = appOn(t, l, cfg, e.d)
	if e.q, err = queue.Open(t.Context(), e.app); err != nil {
		t.Fatal(err)
	}

	e.w = e.q.Workers()
	t.Cleanup(func() { e.q.Close() })

	return e
}

// appOn returns an app whose Queue fields hold cfg, on the database d,
// logging to l.
func appOn(t testing.TB, l *log.Logger, cfg queue.Config, d *db.DB) *velocity.App {
	t.Helper()
	app := apptest.New(t, l, apptest.Fields("Queue", cfg))
	app.DB = d

	return app
}

// openDB opens url, closed when t ends.
func (s *suite) openDB(t testing.TB, url string) *db.DB {
	t.Helper()
	dbs := db.DefaultConfig()
	dbs.URL = config.NewSecret(url)
	d, err := dbhook.Open.(func(context.Context, db.Config) (*db.DB, error))(t.Context(), dbs)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { d.Close() })

	return d
}

// command runs ./shop with args on a new app with the queue commands on
// url, handle adding the handlers, and returns its log.
func command(t testing.TB, url string, handle func(w *queue.Workers, d *db.DB), args ...string) (string, error) {
	return commandCtx(t.Context(), t, url, handle, args...)
}

// commandCtx is command with its own context.
func commandCtx(ctx context.Context, t testing.TB, url string, handle func(w *queue.Workers, d *db.DB), args ...string) (string, error) {
	return commandWith(ctx, t, url, queue.DefaultConfig(), handle, args...)
}

// commandWith is command with its own context and queue settings; an
// empty url names no database.
func commandWith(ctx context.Context, t testing.TB, url string, qcfg queue.Config, handle func(w *queue.Workers, d *db.DB), args ...string) (string, error) {
	t.Helper()
	logFile := filepath.Join(t.TempDir(), "app.log")
	app := apptest.New(t, nil, map[string]any{"LogStack": []string{"file"}, "LogFile": logFile, "DBURL": config.NewSecret(url)}, apptest.Fields("Queue", qcfg))
	if handle == nil {
		handle = func(*queue.Workers, *db.DB) {}
	}

	app.Commands(queue.Commands(handle)...)
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = append([]string{"shop"}, args...)
	err := app.Run(ctx)
	b, rerr := os.ReadFile(logFile)

	return string(b), errors.Join(err, rerr)
}

// has fails t unless s holds each of want.
func has(t testing.TB, s string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Errorf("lacks %q:\n%s", w, s)
		}
	}
}
