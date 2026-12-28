package dbtest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"regexp"
	"strings"
	"sync"
	"testing/fstest"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/log"
)

// lib holds the db and log calls of the migration tests. The suite's own
// tests replace them to fail the checks no database can fail.
var lib = struct {
	migrate       func(ctx context.Context, d *db.DB, fsys fs.FS) ([]db.Migration, error)
	status        func(ctx context.Context, d *db.DB, fsys fs.FS) ([]db.Migration, error)
	newMigrations func(open func(context.Context) (*db.DB, error), fsys fs.FS) migrator
	newLog        func(cfg log.Config, w io.Writer) (*log.Logger, error)
}{
	migrate: db.Migrate,
	status:  db.Status,
	newMigrations: func(open func(context.Context) (*db.DB, error), fsys fs.FS) migrator {
		return db.NewMigrations(open, fsys)
	},
	newLog: log.NewWriter,
}

// migrator is the part of *db.Migrations the suite uses.
type migrator interface {
	// Status writes each file and whether it ran to w.
	Status(ctx context.Context, w io.Writer) error
	// Migrate runs the pending files and logs them to l.
	Migrate(ctx context.Context, l *log.Logger) error
}

// Migrations returns three migrations: one shared file with two statements,
// a pair with a type each engine names its own way, and one that adds a row,
// beside a file and a folder that are not migrations.
func Migrations() fstest.MapFS {
	return fstest.MapFS{
		"0001_users.sql": {Data: []byte(`CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE);
CREATE INDEX users_email ON users (email);`)},
		"0002_keys.postgres.sql": {Data: []byte(`CREATE TABLE keys (id INTEGER PRIMARY KEY, secret BYTEA NOT NULL)`)},
		"0002_keys.sqlite.sql":   {Data: []byte(`CREATE TABLE keys (id INTEGER PRIMARY KEY, secret BLOB NOT NULL)`)},
		"0003_admin.sql":         {Data: []byte(`INSERT INTO users (id, email) VALUES (1, 'admin@example.com')`)},
		"README.md":              {Data: []byte("not a migration")},
		"old/0000_old.sql":       {Data: []byte(`SELEC`)},
	}
}

// Names returns the name of each migration.
func Names(ms []db.Migration) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Name)
	}

	return out
}

func testMigrate(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		ctx := t.Context()
		fsys := Migrations()

		// Before the first run, nothing ran and there is no ledger yet.
		st, err := lib.status(ctx, d, fsys)
		if err != nil || len(st) != 3 || st[0].Ran {
			t.Fatalf("status before: %+v, %v", st, err)
		}

		// The first run makes the ledger and runs each file in name order,
		// the pair's file for this engine.
		ran, err := lib.migrate(ctx, d, fsys)
		if err != nil {
			t.Fatal(err)
		}

		want := "0001_users.sql 0002_keys." + d.Engine().String() + ".sql 0003_admin.sql"
		if got := strings.Join(Names(ran), " "); got != want {
			t.Fatalf("ran %s, want %s", got, want)
		}

		emails, err := db.Query[string](ctx, d, `SELECT email FROM users`)
		if err != nil || len(emails) != 1 {
			t.Fatalf("emails %v, %v", emails, err)
		}

		// The ledger holds a row per file.
		n, err := db.Query[int64](ctx, d, `SELECT count(*) FROM velocity_migrations WHERE hash <> '' AND ms >= 0`)
		if err != nil || n[0] != 3 {
			t.Fatalf("ledger %v, %v", n, err)
		}

		// A second run runs nothing.
		if ran, err := lib.migrate(ctx, d, fsys); err != nil || len(ran) != 0 {
			t.Fatalf("second run: %v, %v", Names(ran), err)
		}

		// A new file is pending, then runs alone.
		fsys["0004_more.sql"] = &fstest.MapFile{Data: []byte(`INSERT INTO users (id, email) VALUES (2, 'b@example.com')`)}
		st, err = lib.status(ctx, d, fsys)
		if err != nil || !st[0].Ran || st[0].RanAt.IsZero() || st[0].RanAt.Location() != time.UTC || st[3].Ran {
			t.Fatalf("status: %+v, %v", st, err)
		}

		if ran, err := lib.migrate(ctx, d, fsys); err != nil || strings.Join(Names(ran), " ") != "0004_more.sql" {
			t.Fatalf("new file: %v, %v", Names(ran), err)
		}
	})
}

func testMigrateChanged(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		ctx := t.Context()
		fsys := Migrations()
		if _, err := lib.migrate(ctx, d, fsys); err != nil {
			t.Fatal(err)
		}

		// A file that ran changes, and a new one waits.
		fsys["0001_users.sql"] = &fstest.MapFile{Data: []byte(`CREATE TABLE users (id INTEGER PRIMARY KEY)`)}
		fsys["0004_more.sql"] = &fstest.MapFile{Data: []byte(`CREATE TABLE more (id INTEGER)`)}

		ran, err := lib.migrate(ctx, d, fsys)
		if !errors.Is(err, db.ErrChanged) || !strings.Contains(err.Error(), "0001_users.sql changed after it ran") || len(ran) != 0 {
			t.Fatalf("got %v, %v; want ErrChanged naming the file", Names(ran), err)
		}

		// Nothing ran, and Status says which file changed.
		st, err := lib.status(ctx, d, fsys)
		if err != nil || !st[0].Changed || st[3].Ran {
			t.Fatalf("status %+v, %v", st, err)
		}
	})
}

func testMigrateFails(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		ctx := t.Context()
		fsys := fstest.MapFS{
			"0001_a.sql": {Data: []byte(`CREATE TABLE a (id INTEGER PRIMARY KEY)`)},
			"0002_b.sql": {Data: []byte(`CREATE TABLE b (id INTEGER); INSERT INTO a (id) VALUES (1); INSERT INTO a (id) VALUES (1)`)},
			"0003_c.sql": {Data: []byte(`CREATE TABLE c (id INTEGER)`)},
		}

		// The second file fails: the error names it and wraps the db error.
		ran, err := lib.migrate(ctx, d, fsys)
		if !errors.Is(err, db.ErrUnique) || !strings.HasPrefix(err.Error(), "0002_b.sql: ") || strings.Join(Names(ran), " ") != "0001_a.sql" {
			t.Fatalf("got %v, %v", Names(ran), err)
		}

		// Its transaction rolled back, and the file after it did not run.
		st, err := lib.status(ctx, d, fsys)
		if err != nil || !st[0].Ran || st[1].Ran || st[2].Ran {
			t.Fatalf("status %+v, %v", st, err)
		}

		_, errB := db.Query[int64](ctx, d, `SELECT count(*) FROM b`)
		_, errC := db.Query[int64](ctx, d, `SELECT count(*) FROM c`)
		if errB == nil || errC == nil {
			t.Errorf("tables b and c: %v, %v; want both missing", errB, errC)
		}

		if n, err := db.Query[int64](ctx, d, `SELECT count(*) FROM a`); err != nil || n[0] != 0 {
			t.Errorf("a has %v rows, %v; want 0", n, err)
		}
	})
}

// testMigrateConcurrent runs two migrations at once on separate
// connections: one waits for the other, and each file runs once.
func testMigrateConcurrent(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		ctx := t.Context()
		fsys := Migrations()

		// A slow first file makes the two overlap.
		slow := `CREATE TABLE slow (id INTEGER); INSERT INTO slow SELECT 1 FROM pg_sleep(0.3)`
		if d.Engine() == db.SQLite {
			slow = `CREATE TABLE slow (id INTEGER); WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 100000) INSERT INTO slow SELECT i FROM n`
		}

		fsys["0000_slow.sql"] = &fstest.MapFile{Data: []byte(slow)}

		var wg sync.WaitGroup
		ran := make([][]db.Migration, 2)
		errs := make([]error, 2)
		took := make([]time.Duration, 2)
		for i := range 2 {
			wg.Go(func() {
				start := time.Now()
				ran[i], errs[i] = lib.migrate(ctx, d, fsys)
				took[i] = time.Since(start)
			})
		}

		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}

		// Between them each file ran once.
		all := append(Names(ran[0]), Names(ran[1])...)
		if len(all) != 4 {
			t.Fatalf("ran %v and %v; want 4 files once", Names(ran[0]), Names(ran[1]))
		}

		n, err := db.Query[int64](ctx, d, `SELECT count(*) FROM velocity_migrations`)
		if err != nil || n[0] != 4 {
			t.Fatalf("ledger %v, %v", n, err)
		}

		t.Logf("ran %v in %v and %v in %v", Names(ran[0]), took[0].Round(time.Millisecond), Names(ran[1]), took[1].Round(time.Millisecond))
	})
}

func testMigrateCommitFails(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		// A deferred foreign key fails at commit; the error names the file.
		fsys := fstest.MapFS{
			"0001_a.sql": {Data: []byte(`CREATE TABLE a (id INTEGER PRIMARY KEY, parent INTEGER REFERENCES a (id) DEFERRABLE INITIALLY DEFERRED);
INSERT INTO a (id, parent) VALUES (1, 99)`)},
		}

		_, err := lib.migrate(t.Context(), d, fsys)
		if !errors.Is(err, db.ErrForeignKey) || !strings.HasPrefix(err.Error(), "0001_a.sql: ") {
			t.Fatalf("got %v; want ErrForeignKey naming the file", err)
		}
	})
}

func testMigrateBadLedger(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		// A table of the ledger's name but not its columns fails both.
		ctx := t.Context()
		if _, err := db.Exec(ctx, d, `CREATE TABLE velocity_migrations (x INTEGER)`); err != nil {
			t.Fatal(err)
		}

		if _, err := lib.migrate(ctx, d, Migrations()); err == nil {
			t.Error("Migrate: no error")
		}

		if _, err := lib.status(ctx, d, Migrations()); err == nil {
			t.Error("Status: no error")
		}

	})
}

// testMigrateTxStatement checks that a file which would end its own
// transaction is refused before anything runs, while trigger and function
// bodies with BEGIN and END run.
func testMigrateTxStatement(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		ctx := t.Context()
		fsys := fstest.MapFS{
			"0001_a.sql": {Data: []byte(`CREATE TABLE a (id INTEGER)`)},
			"0002_b.sql": {Data: []byte("CREATE TABLE b (id INTEGER);\nCOMMIT;\nCREATE TABLE c (id INTEGER);")},
		}

		ran, err := lib.migrate(ctx, d, fsys)
		if !errors.Is(err, db.ErrMigrationFiles) || !strings.Contains(err.Error(), "0002_b.sql has COMMIT at line 2; each file runs in its own transaction, so it may not hold ABORT, BEGIN, COMMIT, END, RELEASE, ROLLBACK, SAVEPOINT or START") || len(ran) != 0 {
			t.Fatalf("got %v, %v; want ErrMigrationFiles naming the file", Names(ran), err)
		}

		if _, err := db.Query[int64](ctx, d, `SELECT count(*) FROM a`); err == nil {
			t.Error("0001_a.sql ran")
		}

		// A body of statements in a trigger or function is no transaction.
		body := fstest.MapFS{
			"0001_t.sql": {Data: []byte(`CREATE TABLE t (n INTEGER); CREATE TABLE log (n INTEGER)`)},
			"0002_trigger.sqlite.sql": {Data: []byte(`CREATE TRIGGER t_log AFTER INSERT ON t BEGIN
	INSERT INTO log (n) VALUES (CASE WHEN new.n > 0 THEN new.n ELSE 0 END);
END;`)},
			"0002_trigger.postgres.sql": {Data: []byte(`CREATE FUNCTION t_log() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	INSERT INTO log (n) VALUES (CASE WHEN NEW.n > 0 THEN NEW.n ELSE 0 END);
	RETURN NEW;
END $$;
CREATE TRIGGER t_log AFTER INSERT ON t FOR EACH ROW EXECUTE FUNCTION t_log();
CREATE FUNCTION two() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1; SELECT 2; END;`)},
		}

		if _, err := lib.migrate(ctx, d, body); err != nil {
			t.Fatal(err)
		}

		if _, err := db.Exec(ctx, d, `INSERT INTO t (n) VALUES (5)`); err != nil {
			t.Fatal(err)
		}

		n, err := db.Query[int64](ctx, d, `SELECT n FROM log`)
		if err != nil || len(n) != 1 || n[0] != 5 {
			t.Fatalf("log %v, %v; want [5]", n, err)
		}
	})
}

func testMigrateDone(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		// A done context stops Migrate before it runs anything.
		done, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := lib.migrate(done, d, Migrations()); !errors.Is(err, context.Canceled) {
			t.Errorf("Migrate: %v", err)
		}

		if _, err := lib.status(done, d, Migrations()); !errors.Is(err, context.Canceled) {
			t.Errorf("Status: %v", err)
		}
	})
}

func testMigrations(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		ctx := t.Context()
		var logs, out bytes.Buffer
		l, err := lib.newLog(log.DefaultConfig(), &logs)
		if err != nil {
			t.Fatal(err)
		}

		// Status lists each file as pending, then Migrate logs each file.
		m := lib.newMigrations(fixed(d), Migrations())
		if err := m.Status(ctx, &out); err != nil {
			t.Fatal(err)
		}

		if !regexp.MustCompile(`(?m)^0001_users.sql +pending$`).MatchString(out.String()) {
			t.Errorf("status before:\n%s", out.String())
		}

		if err := m.Migrate(ctx, l); err != nil {
			t.Fatal(err)
		}

		for _, want := range []string{"msg=migrated file=0001_users.sql ms=", "msg=migrated file=0003_admin.sql ms=", `msg="migrations done" ran=3`} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("logs lack %q:\n%s", want, logs.String())
			}
		}

		// Status lists each file as ran, with its time.
		out.Reset()
		if err := m.Status(ctx, &out); err != nil {
			t.Fatal(err)
		}

		today := time.Now().UTC().Format(time.DateOnly)
		if !regexp.MustCompile(`(?m)^0001_users.sql +ran +` + today + ` \d\d:\d\d:\d\d UTC$`).MatchString(out.String()) {
			t.Errorf("status after:\n%s", out.String())
		}

		// A changed file shows as changed, and Migrate fails.
		changed := Migrations()
		changed["0003_admin.sql"] = &fstest.MapFile{Data: []byte(`SELECT 1`)}
		m = lib.newMigrations(fixed(d), changed)
		out.Reset()
		if err := m.Status(ctx, &out); err != nil || !regexp.MustCompile(`(?m)^0003_admin.sql +changed +\d`).MatchString(out.String()) {
			t.Errorf("status changed: %v\n%s", err, out.String())
		}

		if err := m.Migrate(ctx, l); !errors.Is(err, db.ErrChanged) {
			t.Errorf("migrate changed: %v", err)
		}

		if err := m.Status(ctx, &out); err != nil {
			t.Fatal(err)
		}

		// With no files, Status says so; a bad file set fails it.
		out.Reset()
		if err := lib.newMigrations(fixed(d), fstest.MapFS{}).Status(ctx, &out); err != nil || out.String() != "no migrations\n" {
			t.Errorf("no files: %v, %q", err, out.String())
		}

		bad := fstest.MapFS{"0001_a.sqlite.sql": {Data: []byte(`SELECT 1`)}}
		if err := lib.newMigrations(fixed(d), bad).Status(ctx, &out); !errors.Is(err, db.ErrMigrationFiles) {
			t.Errorf("bad files: %v", err)
		}
	})
}

// fixed returns an open function that returns d.
func fixed(d *db.DB) func(context.Context) (*db.DB, error) {
	return func(context.Context) (*db.DB, error) { return d, nil }
}

// testMigrateRaced checks that a file whose ledger row another process
// wrote with another hash, after the ledger read, is refused in its own
// transaction. The first file plays the other process: it writes the
// second file's row.
func testMigrateRaced(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		ctx := t.Context()
		fsys := fstest.MapFS{
			"0001_a.sql": {Data: []byte(`INSERT INTO velocity_migrations (name, hash, ran_at, ms) VALUES ('0002_b.sql', 'other', CURRENT_TIMESTAMP, 0)`)},
			"0002_b.sql": {Data: []byte(`CREATE TABLE b (id INTEGER)`)},
		}

		ran, err := lib.migrate(ctx, d, fsys)
		if !errors.Is(err, db.ErrChanged) || !strings.Contains(err.Error(), "0002_b.sql") {
			t.Fatalf("got %v; want ErrChanged naming 0002_b.sql", err)
		}

		if got := Names(ran); len(got) != 1 || got[0] != "0001_a.sql" {
			t.Errorf("ran %v; want [0001_a.sql]", got)
		}

		// The second file did not run.
		if _, err := db.Exec(ctx, d, `SELECT * FROM b`); err == nil {
			t.Error("table b exists; want the file not run")
		}
	})
}

// testMigrateRacedSame checks that a file whose ledger row another process
// wrote with the same hash, after the ledger read, is skipped in its own
// transaction, without an error. The first file plays the other process.
func testMigrateRacedSame(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		// The first file records the second as run, with its own hash.
		ctx := t.Context()
		second := `CREATE TABLE b (id INTEGER)`
		sum := sha256.Sum256([]byte(second))
		fsys := fstest.MapFS{
			"0001_a.sql": {Data: []byte(`INSERT INTO velocity_migrations (name, hash, ran_at, ms) VALUES ('0002_b.sql', '` + hex.EncodeToString(sum[:]) + `', CURRENT_TIMESTAMP, 0)`)},
			"0002_b.sql": {Data: []byte(second)},
		}

		// Migrate runs the first and skips the second.
		ran, err := lib.migrate(ctx, d, fsys)
		if got := Names(ran); err != nil || len(got) != 1 || got[0] != "0001_a.sql" {
			t.Fatalf("ran %v, %v; want [0001_a.sql], nil", got, err)
		}

		// The second file did not run.
		if _, err := db.Exec(ctx, d, `SELECT * FROM b`); err == nil {
			t.Error("table b exists; want the file skipped")
		}
	})
}
