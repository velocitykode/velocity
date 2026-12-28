// Package dbtest gives each test its own database, or its own transaction
// on a shared one, that the test ends.
//
// New returns a new SQLite memory database with the app's migrations
// applied, closed when the test ends. It needs the SQLite driver linked,
// in the test file:
//
//	import _ "go.vel.build/velocity/db/sqlite"
//
//	func TestSignup(t *testing.T) {
//		d := dbtest.New(t, os.DirFS("../../database/migrations"))
//		...
//	}
//
// Tx begins a transaction on any database, Postgres included, and rolls it
// back when the test ends, so a test's rows never reach the next test:
//
//	tx := dbtest.Tx(t, d)
//	user, err := factories.Users.Create(t.Context(), tx)
//
// Code under test sees the test's rows only through tx: it should take a
// db.Querier, not a *db.DB. Code that calls DB.Tx itself runs its own
// transaction, outside the test's, and on SQLite waits for the test's write
// lock until its busy timeout fails it.
package dbtest

import (
	"context"
	"io/fs"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/dbhook"
)

// New returns an empty SQLite memory database with the migrations in fsys
// applied, closed when the test ends. It fails the test when a migration
// fails or the SQLite driver is not linked.
func New(t testing.TB, fsys fs.FS) *db.DB {
	t.Helper()

	// Open a new memory database. Without the driver, Open's error names
	// the import.
	cfg := db.DefaultConfig()
	cfg.URL = config.NewSecret("sqlite://:memory:")
	open := dbhook.Open.(func(context.Context, db.Config) (*db.DB, error))
	d, err := open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("dbtest: %v", err)
	}

	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Errorf("dbtest: close: %v", err)
		}
	})

	// Apply the migrations.
	if _, err := db.Migrate(t.Context(), d, fsys); err != nil {
		t.Fatalf("dbtest: migrate: %v", err)
	}

	return d
}

// Tx returns a transaction on d that rolls back when the test ends. It
// fails the test when the transaction cannot begin.
func Tx(t testing.TB, d *db.DB) *db.Tx {
	t.Helper()

	// Begin with a context that outlives the test's, which ends before the
	// rollback runs.
	begin := dbhook.Begin.(func(context.Context, *db.DB) (*db.Tx, func() error, error))
	tx, rollback, err := begin(context.WithoutCancel(t.Context()), d)
	if err != nil {
		t.Fatalf("dbtest: begin: %v", err)
	}

	t.Cleanup(func() {
		if err := rollback(); err != nil {
			t.Errorf("dbtest: rollback: %v", err)
		}
	})

	return tx
}
