package dbtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"testing"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/log"
)

// recorder is a T that keeps what a test reports instead of failing, and
// ends the goroutine on a Fatal as testing does.
type recorder struct {
	*testing.T
	msgs *[]string
}

// Helper does nothing.
func (r recorder) Helper() {}

// Error keeps the message.
func (r recorder) Error(args ...any) { *r.msgs = append(*r.msgs, fmt.Sprint(args...)) }

// Errorf keeps the message.
func (r recorder) Errorf(format string, args ...any) {
	*r.msgs = append(*r.msgs, fmt.Sprintf(format, args...))
}

// Fatal keeps the message and ends the goroutine.
func (r recorder) Fatal(args ...any) {
	r.Error(args...)
	r.T.SkipNow()
}

// Fatalf keeps the message and ends the goroutine.
func (r recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	r.T.SkipNow()
}

// Run runs f as a subtest with a recorder that shares the messages.
func (r recorder) Run(name string, f func(t T)) bool {
	return r.T.Run(name, func(t *testing.T) { f(recorder{T: t, msgs: r.msgs}) })
}

// record runs test with no database and returns what it reported.
func record(t *testing.T, test Test) []string {
	t.Helper()

	// Run it in a subtest, which a Fatal ends.
	var msgs []string
	t.Run("recorded", func(t *testing.T) {
		test(recorder{T: t, msgs: &msgs}, func(t T, fn func(t T, d *db.DB)) { fn(t, nil) })
	})

	return msgs
}

// replace sets lib for the test and restores it after.
func replace(t *testing.T, set func()) {
	t.Helper()

	// Keep lib, then change it.
	saved := lib
	t.Cleanup(func() { lib = saved })
	set()
}

// ran returns no files and no error, whatever it is asked.
func ran(context.Context, *db.DB, fs.FS) ([]db.Migration, error) { return nil, nil }

// quiet is a migrator that writes nothing and never fails.
type quiet struct{}

// Status writes nothing.
func (quiet) Status(context.Context, io.Writer) error { return nil }

// Migrate logs nothing.
func (quiet) Migrate(context.Context, *log.Logger) error { return nil }

// prefixed reports whether msgs are as many as want, each starting with its
// want.
func prefixed(msgs, want []string) bool {
	if len(msgs) != len(want) {
		return false
	}

	for i, m := range msgs {
		if !strings.HasPrefix(m, want[i]) {
			return false
		}
	}

	return true
}

// TestMigrateDoneNotices checks that MigrateDone fails when Migrate and
// Status ignore a done context.
func TestMigrateDoneNotices(t *testing.T) {
	replace(t, func() { lib.migrate, lib.status = ran, ran })

	got := record(t, testMigrateDone)
	if !prefixed(got, []string{"Migrate: <nil>", "Status: <nil>"}) {
		t.Errorf("got %q", got)
	}
}

// TestMigrateTxStatementNotices checks that MigrateTxStatement fails when
// Migrate runs a file that ends its own transaction.
func TestMigrateTxStatementNotices(t *testing.T) {
	replace(t, func() { lib.migrate = ran })

	got := record(t, testMigrateTxStatement)
	if !prefixed(got, []string{"got [], <nil>; want ErrMigrationFiles"}) {
		t.Errorf("got %q", got)
	}
}

// TestMigrationsNotices checks that Migrations fails when the logger cannot
// be made, and on each check when the migrations write and log nothing.
func TestMigrationsNotices(t *testing.T) {
	// A logger that cannot be made stops the test.
	boom := errors.New("no logger")
	replace(t, func() {
		lib.newLog = func(log.Config, io.Writer) (*log.Logger, error) { return nil, boom }
	})

	if got := record(t, testMigrations); !prefixed(got, []string{"no logger"}) {
		t.Errorf("logger: %q", got)
	}

	// Migrations that write and log nothing fail each check.
	replace(t, func() {
		lib.newLog = log.NewWriter
		lib.newMigrations = func(func(context.Context) (*db.DB, error), fs.FS) migrator { return quiet{} }
	})

	want := []string{
		"status before:",
		`logs lack "msg=migrated file=0001_users.sql ms="`,
		`logs lack "msg=migrated file=0003_admin.sql ms="`,
		`logs lack "msg=\"migrations done\" ran=3"`,
		"status after:",
		"status changed: <nil>",
		"migrate changed: <nil>",
		`no files: <nil>, ""`,
		"bad files: <nil>",
	}
	if got := record(t, testMigrations); !prefixed(got, want) {
		t.Errorf("quiet: %q", got)
	}
}
