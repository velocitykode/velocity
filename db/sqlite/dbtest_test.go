package sqlite_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/db/internal/dbtest"
	pub "go.vel.build/velocity/dbtest"
)

// recorder is a testing.TB that keeps what Fatalf and Errorf say, can end
// its context early, and ends the goroutine on Fatalf as testing does.
type recorder struct {
	testing.TB
	ctx  context.Context
	msgs []string
}

// Helper does nothing.
func (r *recorder) Helper() {}

// Context returns ctx when set, else the test's.
func (r *recorder) Context() context.Context {
	if r.ctx != nil {
		return r.ctx
	}

	return r.TB.Context()
}

// Errorf keeps the message.
func (r *recorder) Errorf(format string, args ...any) {
	r.msgs = append(r.msgs, fmt.Sprintf(format, args...))
}

// Fatalf keeps the message and ends the goroutine.
func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	r.TB.SkipNow()
}

// record runs fn in a subtest with a recorder, which it returns after.
func record(t *testing.T, ctx context.Context, fn func(r *recorder)) *recorder {
	t.Helper()

	r := &recorder{ctx: ctx}
	t.Run("recorded", func(t *testing.T) {
		r.TB = t
		fn(r)
	})

	return r
}

// TestDBTestNew checks that New returns a migrated memory database, closed
// when the test ends, and that each test gets its own.
func TestDBTestNew(t *testing.T) {
	var first *db.DB
	t.Run("first", func(t *testing.T) {
		first = pub.New(t, dbtest.Migrations())
		if _, err := db.Exec(t.Context(), first, `INSERT INTO users (id, email) VALUES (2, 'b@example.test')`); err != nil {
			t.Fatal(err)
		}
	})

	// The first is closed now.
	if _, err := db.Query[int64](t.Context(), first, `SELECT count(*) FROM users`); err == nil {
		t.Error("first database still open")
	}

	// A new one has the migrations' rows alone.
	d := pub.New(t, dbtest.Migrations())
	if n, err := db.Query[int64](t.Context(), d, `SELECT count(*) FROM users`); err != nil || n[0] != 1 {
		t.Errorf("new database: %v users, %v; want 1", n, err)
	}
}

// TestDBTestFails checks what New and Tx report when they fail: an open
// that fails, a migration that fails, a close that fails and a begin that
// fails.
func TestDBTestFails(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if r := record(t, ended, func(r *recorder) { pub.New(r, fstest.MapFS{}) }); len(r.msgs) != 1 || !strings.HasPrefix(r.msgs[0], "dbtest: db: driver sqlite: ") {
		t.Errorf("open: %q", r.msgs)
	}

	bad := fstest.MapFS{"0001_bad.sql": {Data: []byte(`SELEC`)}}
	if r := record(t, nil, func(r *recorder) { pub.New(r, bad) }); len(r.msgs) != 1 || !strings.HasPrefix(r.msgs[0], "dbtest: migrate: 0001_bad.sql: ") {
		t.Errorf("migrate: %q", r.msgs)
	}

	// Closing the database first makes the test's close fail, and a begin
	// on it fail.
	r := record(t, nil, func(r *recorder) {
		d := pub.New(r, fstest.MapFS{})
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}

		pub.Tx(r, d)
	})
	if len(r.msgs) != 2 || !strings.HasPrefix(r.msgs[0], "dbtest: begin: ") || !strings.HasPrefix(r.msgs[1], "dbtest: close: ") {
		t.Errorf("closed: %q", r.msgs)
	}
}
