package sqlite_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	velocity "go.vel.build/velocity"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/db/internal/dbtest"
	_ "go.vel.build/velocity/session/cookie"
	_ "go.vel.build/velocity/storage/local"
)

func TestMigrateFiles(t *testing.T) {
	d, err := dbOpen(t.Context(), "sqlite://:memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	ctx := t.Context()
	cases := map[string]fstest.MapFS{
		"0001_a has both a shared file and an engine file": {
			"0001_a.sql": {Data: []byte(`SELECT 1`)}, "0001_a.sqlite.sql": {Data: []byte(`SELECT 1`)},
		},
		"0001_a needs both 0001_a.postgres.sql and 0001_a.sqlite.sql": {
			"0001_a.sqlite.sql": {Data: []byte(`SELECT 1`)},
		},
		`"0002_\x1b[31mred.sql" has a character status cannot print`: {
			"0002_\x1b[31mred.sql": {Data: []byte(`SELECT 1`)},
		},
	}
	for want, fsys := range cases {
		if _, err := db.Migrate(ctx, d, fsys); !errors.Is(err, db.ErrMigrationFiles) || !strings.Contains(err.Error(), want) {
			t.Errorf("Migrate: %v; want %q", err, want)
		}

		if _, err := db.Status(ctx, d, fsys); !errors.Is(err, db.ErrMigrationFiles) {
			t.Errorf("Status: %v; want ErrMigrationFiles", err)
		}
	}

	// A folder that is not there fails.
	if _, err := db.Migrate(ctx, d, os.DirFS("/no/such/folder")); err == nil {
		t.Error("missing folder: no error")
	}

	// A file that cannot be read fails.
	broken := fstest.MapFS{"0001_a.sql": {Data: []byte(`SELECT 1`), Mode: os.ModeSymlink}}
	if _, err := db.Migrate(ctx, d, broken); err == nil {
		t.Error("unreadable file: no error")
	}

	// No files is nothing to run.
	if ran, err := db.Migrate(ctx, d, fstest.MapFS{}); err != nil || len(ran) != 0 {
		t.Errorf("no files: %v, %v", ran, err)
	}
}

// TestMigrationsCLI runs ./app db migrate and db status, velocity's
// built-ins, on a real app and database: app.DB over the files in
// DBMigrations, database/migrations by default.
func TestMigrationsCLI(t *testing.T) {
	ctx := t.Context()

	// Work in a folder with the migration files and DB_URL naming a file.
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.CopyFS("database/migrations", dbtest.Migrations()); err != nil {
		t.Fatal(err)
	}

	url := "sqlite://" + dir + "/app.db"

	// The app logs to a file, so the test can read the lines.
	logFile := dir + "/app.log"
	cfg := struct {
		LogStack      []string
		LogFile       string
		CacheDriver   string
		StorageDriver string
		SessionDriver string
		AppKey        config.Secret
		DBURL         config.Secret
	}{[]string{"file"}, logFile, "memory", "local", "cookie", config.NewSecret(crypt.NewKey()), config.NewSecret(url)}

	// db migrate runs each file and logs it.
	app, err := velocity.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"shop", "db", "migrate"}
	if err := app.Run(ctx); err != nil {
		t.Fatalf("db migrate: %v", err)
	}

	// db status opens the same database again, on a new app.
	app, err = velocity.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	os.Args = []string{"shop", "db", "status"}
	if err := app.Run(ctx); err != nil {
		t.Fatalf("db status: %v", err)
	}

	logs, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"msg=migrated file=0001_users.sql ms=", `msg="migrations done" ran=3`} {
		if !strings.Contains(string(logs), want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}

	// The same files now all show as ran.
	var out bytes.Buffer
	m := db.NewMigrations(func(ctx context.Context) (*db.DB, error) { return dbOpen(ctx, url) }, os.DirFS("database/migrations"))
	if err := m.Status(ctx, &out); err != nil || strings.Count(out.String(), " ran ") != 3 {
		t.Fatalf("status: %v\n%s", err, out.String())
	}

	if err := errors.Join(m.Close(), m.Close()); err != nil {
		t.Fatal(err)
	}

	// A folder DBMigrations names that is missing fails db status.
	other := struct {
		CacheDriver, StorageDriver string
		DBURL                      config.Secret
		DBMigrations               string
	}{"memory", "local", config.NewSecret(url), "no/such/folder"}
	app, err = velocity.New(ctx, other)
	if err != nil {
		t.Fatal(err)
	}

	os.Args = []string{"shop", "db", "status"}
	if err := app.Run(ctx); err == nil || !strings.Contains(err.Error(), "no/such/folder") {
		t.Errorf("db status on a missing folder: %v", err)
	}

	// A scheme no driver opens is refused when the app starts.
	cfg.DBURL = config.NewSecret("mysql://x")
	if _, err := velocity.New(ctx, cfg); !errors.Is(err, db.ErrNoDriver) {
		t.Errorf("New: %v, want ErrNoDriver", err)
	}

	// An open that fails fails both commands.
	bad := db.NewMigrations(func(ctx context.Context) (*db.DB, error) { return dbOpen(ctx, "mysql://x") }, dbtest.Migrations())
	if err := bad.Migrate(ctx, nil); !errors.Is(err, db.ErrNoDriver) {
		t.Errorf("Migrate: %v, want ErrNoDriver", err)
	}

	if err := bad.Status(ctx, &out); !errors.Is(err, db.ErrNoDriver) {
		t.Errorf("Status: %v, want ErrNoDriver", err)
	}
}

// TestMigrateUnreadableRow checks that a ledger row another writer left
// unreadable, written after the ledger read, fails the file it names. The
// first file plays the other writer; Postgres's typed columns refuse such a
// row, so the test is SQLite's.
func TestMigrateUnreadableRow(t *testing.T) {
	each(t, func(t *testing.T, d *db.DB) {
		fsys := fstest.MapFS{
			"0001_a.sql": {Data: []byte(`INSERT INTO migrations (name, hash, ran_at, ms) VALUES ('0002_b.sql', 'other', 'not a time', 0)`)},
			"0002_b.sql": {Data: []byte(`CREATE TABLE b (id INTEGER)`)},
		}

		_, err := db.Migrate(t.Context(), d, fsys)
		if err == nil || errors.Is(err, db.ErrChanged) || !strings.HasPrefix(err.Error(), "0002_b.sql: ") {
			t.Fatalf("got %v; want a read error naming 0002_b.sql", err)
		}
	})
}

// TestMigrateLocked checks that Migrate gives up when its context ends
// while another connection holds the write lock: first while it makes the
// ledger, then while it begins a file.
func TestMigrateLocked(t *testing.T) {
	ctx := t.Context()
	url := "sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "test.db"))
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

	// locked runs Migrate with a short deadline while other holds the lock.
	locked := func(fsys fstest.MapFS) error {
		return other.Tx(ctx, func(*db.Tx) error {
			short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()

			_, err := db.Migrate(short, d, fsys)

			return err
		})
	}

	// No ledger yet: making it waits for the lock.
	fsys := fstest.MapFS{"0001_a.sql": {Data: []byte(`CREATE TABLE a (id INTEGER)`)}}
	if err := locked(fsys); err == nil {
		t.Fatal("ledger: no error")
	}

	// With the ledger made, beginning the pending file waits for the lock.
	if _, err := db.Migrate(ctx, d, fstest.MapFS{}); err != nil {
		t.Fatal(err)
	}

	err = locked(fsys)
	if err == nil || !strings.HasPrefix(err.Error(), "0001_a.sql: ") {
		t.Fatalf("begin: got %v; want an error naming 0001_a.sql", err)
	}

	// Once the lock is free the file runs.
	if ran, err := db.Migrate(ctx, d, fsys); err != nil || len(ran) != 1 {
		t.Fatalf("after: %v, %v", dbtest.Names(ran), err)
	}
}

// TestMigrateTableCase checks that a table Migrations of another tool is
// seen, as SQLite takes a name in any case.
func TestMigrateTableCase(t *testing.T) {
	d, err := dbOpen(t.Context(), "sqlite://:memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := db.Exec(t.Context(), d, `CREATE TABLE Migrations (id INTEGER, batch INTEGER)`); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Migrate(t.Context(), d, dbtest.Migrations()); err == nil || !strings.Contains(err.Error(), "belongs to something else") {
		t.Errorf("Migrate = %v, want it to stop", err)
	}
}
