package postgres_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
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

// TestMigrateOtherSchema checks that a table migrations in another schema on
// the search path is left alone, whoever made it: the app's own goes to the
// first schema.
func TestMigrateOtherSchema(t *testing.T) {
	for name, table := range map[string]string{
		"another tool's": `(id INTEGER, migration TEXT, batch INTEGER)`,
		"another app's":  `(name TEXT PRIMARY KEY, hash TEXT NOT NULL, ran_at TIMESTAMP NOT NULL, ms BIGINT NOT NULL)`,
	} {
		t.Run(name, func(t *testing.T) {
			// Make their table in a schema behind the app's own.
			ctx := t.Context()
			theirs := schema(t, serverURL(t))
			raw, err := sql.Open("pgx", theirs)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()

			if _, err := raw.ExecContext(ctx, `CREATE TABLE migrations `+table); err != nil {
				t.Fatal(err)
			}

			_, second, _ := strings.Cut(theirs, "search_path=")
			d, err := dbOpen(ctx, schema(t, serverURL(t))+","+second)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()

			// Status sees no file that ran, and Migrate runs each once.
			fsys := dbtest.Migrations()
			if files, err := db.Status(ctx, d, fsys); err != nil || len(files) != 3 || files[0].Ran {
				t.Errorf("Status = %+v, %v, want 3 pending", files, err)
			}

			for _, want := range []int{3, 0} {
				if ran, err := db.Migrate(ctx, d, fsys); err != nil || len(ran) != want {
					t.Errorf("Migrate ran %v, %v, want %d files", dbtest.Names(ran), err, want)
				}
			}

			if files, err := db.Status(ctx, d, fsys); err != nil || len(files) != 3 || !files[2].Ran {
				t.Errorf("Status = %+v, %v, want 3 that ran", files, err)
			}

			var n int
			if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM migrations`).Scan(&n); err != nil || n != 0 {
				t.Errorf("their table has %d rows, %v, want none", n, err)
			}
		})
	}
}

// TestMigrateDeploy checks a deploy where a copy of the app that writes the
// ledger under its earlier name migrates an empty database at the same time:
// Migrate waits for it, then stops with the line to run.
func TestMigrateDeploy(t *testing.T) {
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

	// The other copy holds its lock, and makes its ledger while Migrate waits.
	got := make(chan error, 1)
	err = other.Tx(ctx, func(tx *db.Tx) error {
		if _, err := db.Exec(ctx, tx, `SELECT pg_advisory_xact_lock(hashtext('velocity_migrations'))`); err != nil {
			return err
		}

		go func() {
			_, err := db.Migrate(ctx, d, dbtest.Migrations())
			got <- err
		}()

		select {
		case err := <-got:
			t.Errorf("Migrate = %v before the other copy was done", err)
			got <- err
		case <-time.After(300 * time.Millisecond):
		}

		_, err := db.Exec(ctx, tx, `CREATE TABLE velocity_migrations (name TEXT PRIMARY KEY, hash TEXT NOT NULL, ran_at TIMESTAMP NOT NULL, ms BIGINT NOT NULL)`)

		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := <-got; err == nil || !strings.Contains(err.Error(), ".velocity_migrations RENAME TO migrations") {
		t.Errorf("Migrate = %v, want the line to run", err)
	}
}

// TestMigrateEmptyTable checks that a table migrations without a column is no
// ledger.
func TestMigrateEmptyTable(t *testing.T) {
	each(t, func(t *testing.T, d *db.DB) {
		if _, err := db.Exec(t.Context(), d, `CREATE TABLE migrations ()`); err != nil {
			t.Fatal(err)
		}

		if _, err := db.Migrate(t.Context(), d, dbtest.Migrations()); err == nil || !strings.Contains(err.Error(), "belongs to something else") {
			t.Errorf("Migrate = %v, want it to stop", err)
		}
	})
}

// TestMigrateRenameLine checks the line Migrate and Status give for a ledger
// under its earlier name: it names the schema, quoted, and runs as it is on a
// connection that looks in another schema first, where it changes nothing.
func TestMigrateRenameLine(t *testing.T) {
	// Work in a database of its own, since the test needs the schema public.
	ctx := t.Context()
	server, err := sql.Open("pgx", serverURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	name := "test_" + strings.ToLower(rand.Text())
	if _, err := server.ExecContext(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatal(err)
	}
	defer server.ExecContext(context.WithoutCancel(ctx), `DROP DATABASE `+name+` WITH (FORCE)`)

	u, err := url.Parse(serverURL(t))
	if err != nil {
		t.Fatal(err)
	}

	// The connection that runs the line looks in other first, as psql looks
	// in a schema named as its user.
	u.Path = "/" + name
	first := *u
	q := first.Query()
	q.Set("search_path", "other,public")
	first.RawQuery = q.Encode()
	raw, err := sql.Open("pgx", first.String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	const cols = ` (name TEXT PRIMARY KEY, hash TEXT NOT NULL, ran_at TIMESTAMP NOT NULL, ms BIGINT NOT NULL)`
	for _, c := range []struct{ schema, prefix string }{
		{"public", `"public".`},
		{"app", `"app".`},
		{`My "App"; x`, `"My ""App""; x".`},
	} {
		for _, both := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s both=%v", c.schema, both), func(t *testing.T) {
				// Make the ledger under its earlier name, with one row, and
				// for both an empty one beside it.
				quoted := `"` + strings.ReplaceAll(c.schema, `"`, `""`) + `"`
				setup := `DROP SCHEMA IF EXISTS other CASCADE; CREATE SCHEMA other;
CREATE TABLE other.velocity_migrations` + cols + `; CREATE TABLE other.migrations` + cols + `;
INSERT INTO other.migrations VALUES ('theirs', 'x', now(), 0);
DROP SCHEMA IF EXISTS ` + quoted + ` CASCADE; CREATE SCHEMA ` + quoted + `;
CREATE TABLE ` + quoted + `.velocity_migrations` + cols + `;
INSERT INTO ` + quoted + `.velocity_migrations VALUES ('0000_gone.sql', 'x', now(), 0);`
				want := "ALTER TABLE " + c.prefix + "velocity_migrations RENAME TO migrations"
				if both {
					setup += `CREATE TABLE ` + quoted + `.migrations` + cols
					want = "INSERT INTO " + c.prefix + "migrations (name, hash, ran_at, ms) SELECT name, hash, ran_at, ms FROM " + c.prefix + "velocity_migrations"
				}

				if _, err := raw.ExecContext(ctx, setup); err != nil {
					t.Fatal(err)
				}

				// Open the app's database on that schema; pgx wants %20 for a space.
				app := *u
				q := app.Query()
				q.Set("search_path", quoted)
				app.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
				d, err := dbOpen(ctx, app.String())
				if err != nil {
					t.Fatal(err)
				}
				defer d.Close()

				// Both commands give the line, and it is all that follows.
				_, merr := db.Migrate(ctx, d, dbtest.Migrations())
				_, serr := db.Status(ctx, d, dbtest.Migrations())
				for _, err := range []error{merr, serr} {
					if err == nil || !strings.HasSuffix(err.Error(), "then try again: "+want) {
						t.Fatalf("got %v, want the line %s", err, want)
					}
				}

				// It runs as it is. Run again at once it fails, and the files
				// run after.
				if _, err := raw.ExecContext(ctx, want); err != nil {
					t.Fatal(err)
				}

				if _, err := raw.ExecContext(ctx, want); err == nil {
					t.Error("the line ran twice")
				}

				if ran, err := db.Migrate(ctx, d, dbtest.Migrations()); err != nil || len(ran) != 3 {
					t.Errorf("after the line ran %v, %v, want 3 files", dbtest.Names(ran), err)
				}

				// The ledger has its row and theirs, and the other schema's
				// tables hold what they held.
				var n int
				err = raw.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM `+quoted+`.migrations) * 100
+ (SELECT count(*) FROM other.migrations) * 10 + (SELECT count(*) FROM other.velocity_migrations)`).Scan(&n)
				if err != nil || n != 410 {
					t.Errorf("rows %d, %v, want 4 in the ledger, 1 and 0 in the other schema", n, err)
				}
			})
		}
	}
}
