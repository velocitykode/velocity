package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/db/internal/dbtest"
	"go.vel.build/velocity/internal/dbhook"
)

// TestMigrateCanceled checks that a migration cancelled while it runs
// fails with the cancel alone, rolls back, and leaves the lock free.
func TestMigrateCanceled(t *testing.T) {
	each(t, func(t *testing.T, d *db.DB) {
		if d.Engine() != db.Postgres {
			t.Skip("the advisory lock and pg_sleep are Postgres's")
		}

		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		slow := fstest.MapFS{"0001_slow.sql": {Data: []byte(`CREATE TABLE slow (n INTEGER); SELECT pg_sleep(5)`)}}
		_, err := db.Migrate(ctx, d, slow)
		if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "bad connection") {
			t.Fatalf("got %q; want the deadline alone", err)
		}

		// The next run takes the lock and runs the file again.
		fast := fstest.MapFS{"0001_slow.sql": {Data: []byte(`CREATE TABLE slow (n INTEGER)`)}}
		if ran, err := db.Migrate(t.Context(), d, fast); err != nil || len(ran) != 1 {
			t.Fatalf("next run: %v, %v", dbtest.Names(ran), err)
		}
	})
}

// TestMigrateLocked checks that Migrate gives up when its context ends
// while another connection holds the migration lock, and runs once it is
// free.
func TestMigrateLocked(t *testing.T) {
	ctx := t.Context()
	url := schema(t, serverURL(t))
	d, err := dbOpen(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	other, err := dbOpen(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	// Migrate waits for the lock other holds until its deadline.
	fsys := fstest.MapFS{"0001_a.sql": {Data: []byte(`CREATE TABLE a (id INTEGER)`)}}
	err = other.Tx(ctx, func(tx *db.Tx) error {
		if _, err := db.Exec(ctx, tx, `SELECT pg_advisory_xact_lock(hashtext('velocity_migrations'))`); err != nil {
			return err
		}

		short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()

		_, err := db.Migrate(short, d, fsys)

		return err
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v; want the deadline", err)
	}

	// Once the lock is free the file runs.
	if ran, err := db.Migrate(ctx, d, fsys); err != nil || len(ran) != 1 {
		t.Fatalf("after: %v, %v", dbtest.Names(ran), err)
	}
}

// TestMigrateLockTimeout checks that each migration file runs with a 10s
// lock_timeout, so DDL queued behind a long read gives up.
func TestMigrateLockTimeout(t *testing.T) {
	ctx := t.Context()
	d, err := dbOpen(ctx, schema(t, serverURL(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	check := `DO $$ BEGIN IF current_setting('lock_timeout') <> '10s' THEN RAISE EXCEPTION 'lock_timeout is %', current_setting('lock_timeout'); END IF; END $$`
	if _, err := db.Migrate(ctx, d, fstest.MapFS{"0001_check.sql": {Data: []byte(check)}}); err != nil {
		t.Errorf("Migrate = %v, want the file to see lock_timeout 10s", err)
	}
}

// TestMigrateLockWait checks that Migrate gives up waiting for another
// process's migration lock after its own wait, even when the caller's
// context has no deadline.
func TestMigrateLockWait(t *testing.T) {
	// Shorten the wait for the test.
	wait := dbhook.LockWait.(*time.Duration)
	old := *wait
	*wait = 300 * time.Millisecond
	t.Cleanup(func() { *wait = old })

	ctx := t.Context()
	url := schema(t, serverURL(t))
	d, err := dbOpen(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	other, err := dbOpen(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	// Another connection holds the lock while Migrate waits on ctx, which
	// has no deadline.
	fsys := fstest.MapFS{"0001_a.sql": {Data: []byte(`CREATE TABLE a (id INTEGER)`)}}
	start := time.Now()
	err = other.Tx(ctx, func(tx *db.Tx) error {
		if _, err := db.Exec(ctx, tx, `SELECT pg_advisory_xact_lock(hashtext('velocity_migrations'))`); err != nil {
			return err
		}

		_, err := db.Migrate(ctx, d, fsys)

		return err
	})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "wait for the migration lock, up to 300ms") || time.Since(start) > 10*time.Second {
		t.Fatalf("got %v after %v; want the lock wait's deadline", err, time.Since(start))
	}
}
