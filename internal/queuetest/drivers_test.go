package queuetest

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/queue"
)

// init registers the database driver that opens nothing.
func init() { db.Register(stubDB{}) }

// TestOtherNotices checks that other fails when its logger or its queue
// cannot be made, and counted when the store refuses.
func TestOtherNotices(t *testing.T) {
	// A driver that is not there.
	if got := record(t, func(t testing.TB) { other(t, "nope") }); !prefixed(got, []string{"queue: no driver"}) {
		t.Errorf("no driver: %q", got)
	}

	// A store that refuses the count.
	got := record(t, func(t testing.TB) {
		q, _, _ := other(t, "queuetest-refusing")
		counted(t, q)
	})
	if !prefixed(got, []string{"store down"}) {
		t.Errorf("counted: %q", got)
	}

	// A logger that cannot be made.
	replaceLog(t)
	if got := record(t, func(t testing.TB) { other(t, "memory") }); !prefixed(got, []string{"no logger"}) {
		t.Errorf("logger: %q", got)
	}
}

// replaceMem makes the memory driver open what mk makes for the test, and
// restores it after.
func replaceMem(t *testing.T, mk func() queue.Store) {
	saved := newMem
	t.Cleanup(func() { newMem = saved })
	newMem = mk
}

// TestOtherCommandsNotices checks that OtherCommands passes the memory
// driver, and fails one whose store holds a job or refuses, and commands
// that stop before they run.
func TestOtherCommandsNotices(t *testing.T) {
	s := &suite{}

	// Each command works on the memory driver.
	if got := record(t, func(t testing.TB) { s.testOtherCommands(t) }); len(got) != 0 {
		t.Errorf("ok: %q", got)
	}

	// A new store that holds a job runs it.
	t.Run("held", func(t *testing.T) {
		replaceMem(t, func() queue.Store {
			m := &mem{}
			m.Push(context.Background(), queue.Record{Queue: "default", Name: "welcome_mail", Payload: `{"user_id":1}`})

			return m
		})
		if got := record(t, func(t testing.TB) { s.testOtherCommands(t) }); !prefixed(got, []string{"a job ran on a new, empty memory store"}) {
			t.Errorf("got %q", got)
		}
	})

	// A store that refuses fails status and work.
	t.Run("refused", func(t *testing.T) {
		replaceMem(t, func() queue.Store {
			return &bad{
				Store:  &mem{},
				counts: func(queue.Store, context.Context) ([]queue.Count, error) { return nil, errBroken },
				claim: func(queue.Store, context.Context, []string, map[string]time.Duration, int) ([]queue.Record, error) {
					return nil, errBroken
				},
			}
		})
		if got := record(t, func(t testing.TB) { s.testOtherCommands(t) }); !prefixed(got, []string{"[queue status] = ", "[queue work --once] = "}) {
			t.Errorf("got %q", got)
		}
	})

	// A database for the memory driver, and drivers that all work.
	got := record(t, func(t testing.TB) { otherCommands(t, "queuetest-stub://x", "memory", "memory", "memory") })
	want := []string{"a database was opened", "[queue status] on a refusing store", "[queue retry 1] on a refusing store", "[queue drop 1] on a refusing store", "status on driver memory = "}
	if !prefixed(got, want) {
		t.Errorf("all work: %q", got)
	}
}

// stubDB opens no database: the app's DB connects on first use, which the
// commands of a driver with no database never make.
type stubDB struct{}

// Schemes returns queuetest-stub.
func (stubDB) Schemes() []string { return []string{"queuetest-stub"} }

// Engine returns SQLite.
func (stubDB) Engine() db.Engine { return db.SQLite }

// Open refuses.
func (stubDB) Open(context.Context, string) (*sql.DB, func() error, error) {
	return nil, nil, errors.New("queuetest-stub opens nothing")
}

// Kind knows no constraint error.
func (stubDB) Kind(error) error { return nil }

// TestNewSuiteNotices checks that the suite fails when queue table cannot
// write its files.
func TestNewSuiteNotices(t *testing.T) {
	// A folder where the first file's name is taken by a folder.
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "0001_jobs_1.postgres.sql"), 0o755); err != nil {
		t.Fatal(err)
	}

	got := recordOn(t, &recorder{dir: dir}, func(t testing.TB) { newSuite(t, nil) })
	if len(got) != 1 || !strings.Contains(got[0], "0001_jobs_1.postgres.sql") {
		t.Errorf("got %q", got)
	}
}
