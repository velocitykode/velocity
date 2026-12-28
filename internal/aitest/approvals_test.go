package aitest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/dbhook"
)

// init registers the stub engines refuse is tested on.
func init() {
	db.Register(stubDriver{scheme: "aitest-pg", engine: db.Postgres})
	db.Register(stubDriver{scheme: "aitest-lite", engine: db.SQLite})
}

// recorder is a T that keeps what a test reports instead of failing, and
// ends the goroutine on a Fatal as testing does.
type recorder struct {
	testing.TB
	mu   sync.Mutex
	msgs []string
}

// Helper does nothing.
func (r *recorder) Helper() {}

// Error keeps the message.
func (r *recorder) Error(args ...any) { r.add(fmt.Sprint(args...)) }

// Errorf keeps the message.
func (r *recorder) Errorf(format string, args ...any) { r.add(fmt.Sprintf(format, args...)) }

// Fatal keeps the message and ends the goroutine.
func (r *recorder) Fatal(args ...any) {
	r.Error(args...)
	r.TB.SkipNow()
}

// Fatalf keeps the message and ends the goroutine.
func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	r.TB.SkipNow()
}

// add keeps msg.
func (r *recorder) add(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
}

// record runs f in a subtest with a recorder and returns what it reported.
func record(t *testing.T, f func(t testing.TB)) []string {
	t.Helper()

	// Run it in a subtest, which a Fatal ends.
	r := &recorder{}
	t.Run("recorded", func(t *testing.T) {
		r.TB = t
		f(r)
	})

	return r.msgs
}

// stubDriver opens a database of engine on which every statement runs and
// changes nothing, except one that holds the text after the URL's ://,
// which fails.
type stubDriver struct {
	scheme string
	engine db.Engine
}

// Schemes returns its one scheme.
func (s stubDriver) Schemes() []string { return []string{s.scheme} }

// Engine returns its engine.
func (s stubDriver) Engine() db.Engine { return s.engine }

// Open returns a pool whose statements fail when they hold the URL's text.
func (s stubDriver) Open(_ context.Context, url string) (*sql.DB, func() error, error) {
	_, fail, _ := strings.Cut(url, "://")

	return sql.OpenDB(stubConn{fail: fail}), nil, nil
}

// Kind knows no constraint error.
func (stubDriver) Kind(error) error { return nil }

// stubConn is a connection, and its own connector, whose statements fail
// when they hold fail.
type stubConn struct{ fail string }

// Connect returns the connection.
func (c stubConn) Connect(context.Context) (driver.Conn, error) { return c, nil }

// Driver returns no driver; the pool never asks for one.
func (stubConn) Driver() driver.Driver { return nil }

// Prepare refuses, as every statement runs through ExecContext.
func (stubConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("no prepare") }

// Close does nothing.
func (stubConn) Close() error { return nil }

// Begin refuses.
func (stubConn) Begin() (driver.Tx, error) { return nil, errors.New("no transactions") }

// ExecContext runs query, which fails when it holds fail.
func (c stubConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if c.fail != "" && strings.Contains(query, c.fail) {
		return nil, errors.New("refused: " + c.fail)
	}

	return driver.RowsAffected(0), nil
}

// stub opens the stub database of scheme that fails statements holding
// fail.
func stub(t testing.TB, scheme, fail string) *db.DB {
	t.Helper()
	cfg := db.DefaultConfig()
	cfg.URL = config.NewSecret(scheme + "://" + fail)
	d, err := dbhook.Open.(func(context.Context, db.Config) (*db.DB, error))(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { d.Close() })

	return d
}

// TestNextNotices checks that next fails when no event of its type comes
// in time.
func TestNextNotices(t *testing.T) {
	// Wait on the fake clock, in a subtest that the Fatal ends.
	r := &recorder{}
	t.Run("recorded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r.TB = t
			ch := make(chan any, 1)
			ch <- "not a Finished"
			next[ai.Finished](r, ch)
		})
	})

	if len(r.msgs) != 1 || r.msgs[0] != "no ai.Finished" {
		t.Errorf("got %q", r.msgs)
	}
}

// TestStateNotices checks that state fails when the pause cannot be read.
func TestStateNotices(t *testing.T) {
	r := &rig{}
	c, err := ai.NewClient(apptest.New(t, nil), NewModel())
	if err != nil {
		t.Fatal(err)
	}

	r.c = c
	got := record(t, func(t testing.TB) { r.state(t, "p1") })
	if len(got) != 1 || !strings.Contains(got[0], ai.ErrNoStore.Error()) {
		t.Errorf("got %q", got)
	}
}

// TestRefusePostgres checks that refuse writes each of its triggers on
// Postgres.
func TestRefusePostgres(t *testing.T) {
	for _, kind := range []string{"garble", "skipclaim", "skipsettle", "insert", "delete", "claim", "save", "settle"} {
		if got := record(t, func(t testing.TB) { refuse(t, stub(t, "aitest-pg", ""), kind) }); len(got) != 0 {
			t.Errorf("%s: %q", kind, got)
		}
	}
}

// TestRefuseNotices checks that refuse fails when the database refuses a
// function or a trigger, on either engine.
func TestRefuseNotices(t *testing.T) {
	for _, c := range []struct{ scheme, fail string }{
		{"aitest-pg", "ai_refuse() RETURNS"},
		{"aitest-pg", "ai_skip() RETURNS"},
		{"aitest-pg", "ai_garble() RETURNS"},
		{"aitest-pg", "CREATE TRIGGER"},
		{"aitest-lite", "CREATE TRIGGER"},
	} {
		got := record(t, func(t testing.TB) { refuse(t, stub(t, c.scheme, c.fail), "insert") })
		if len(got) != 1 || got[0] != "refused: "+c.fail {
			t.Errorf("%s %q: %q", c.scheme, c.fail, got)
		}
	}
}
