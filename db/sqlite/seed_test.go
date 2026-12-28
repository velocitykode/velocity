package sqlite_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"testing"
	"testing/fstest"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/db/internal/dbtest"
	"go.vel.build/velocity/fake"
)

// account is a row of the suite's users table.
type account struct {
	ID    int64  `db:"id"`
	Email string `db:"email"`
}

// accounts makes users rows, ids from 100.
var accounts = db.NewFactory(`INSERT INTO users (id, email) VALUES ($1, $2) RETURNING id, email`, fake.New,
	func(n int, f *fake.Faker) account { return account{ID: int64(100 + n), Email: f.Email(n)} },
	func(a account) []any { return []any{a.ID, a.Email} })

// TestSeedCLI runs ./app db seed, from velocity.SeedCommand, on a real app
// and database, in a source checkout: it refuses pending or changed migrations, adds the rows in one
// transaction, and fails on a second run.
func TestSeedCLI(t *testing.T) {
	ctx := t.Context()

	// Work in a source checkout with the migration files.
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("go.mod", []byte("module shop\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.CopyFS("database/migrations", dbtest.Migrations()); err != nil {
		t.Fatal(err)
	}

	url := "sqlite://" + escape.Replace(dir) + "/app.db"
	files := "database/migrations"

	// folder writes fsys to a new folder and returns its path.
	folder := func(fsys fs.FS) string {
		path := t.TempDir()
		if err := os.CopyFS(path, fsys); err != nil {
			t.Fatal(err)
		}

		return path
	}

	// run runs ./shop with args, over url, the files in the folder files and
	// seed, on a new app.
	run := func(url, files string, seed db.Seed, args ...string) error {
		cfg := struct {
			LogStack      []string
			CacheDriver   string
			StorageDriver string
			SessionDriver string
			AppKey        config.Secret
			DBURL         config.Secret
			DBMigrations  string
		}{[]string{"file"}, "memory", "local", "cookie", config.NewSecret(crypt.NewKey()), config.NewSecret(url), files}
		app, err := velocity.New(ctx, cfg)
		if err != nil {
			return err
		}

		app.Commands(velocity.SeedCommand(seed))
		old := os.Args
		t.Cleanup(func() { os.Args = old })
		os.Args = append([]string{"shop"}, args...)

		return app.Run(ctx)
	}

	// seed adds a fixed user and three made ones.
	seed := func(ctx context.Context, tx *db.Tx) error {
		if _, err := accounts.Create(ctx, tx, func(a *account) { a.Email = "demo@example.test" }); err != nil {
			return err
		}

		_, err := accounts.CreateN(ctx, tx, 3)
		return err
	}

	// Before db migrate, seed refuses.
	if err := run(url, files, seed, "db", "seed"); err == nil || err.Error() != "db: 3 pending migrations; run db migrate" {
		t.Fatalf("pending: %v", err)
	}

	// After it, seed adds the rows.
	if err := run(url, files, seed, "db", "migrate"); err != nil {
		t.Fatal(err)
	}

	if err := run(url, files, seed, "db", "seed"); err != nil {
		t.Fatalf("db seed: %v", err)
	}

	d, err := dbOpen(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	count := func() int64 {
		n, err := db.Query[int64](ctx, d, `SELECT count(*) FROM users`)
		if err != nil {
			t.Fatal(err)
		}

		return n[0]
	}

	// The admin row from the migrations, then the four seeded.
	if n := count(); n != 5 {
		t.Fatalf("%d users; want 5", n)
	}

	// A second run fails on the unique email and adds nothing.
	if err := run(url, files, seed, "db", "seed"); !errors.Is(err, db.ErrUnique) || count() != 5 {
		t.Errorf("second seed: %v, %d users; want ErrUnique and 5", err, count())
	}

	// A seed that fails rolls back what it added.
	boom := errors.New("boom")
	failing := func(ctx context.Context, tx *db.Tx) error {
		if _, err := accounts.CreateN(ctx, tx, 2); err != nil {
			return err
		}

		return boom
	}
	if err := run(url, files, failing, "db", "seed"); !errors.Is(err, boom) || count() != 5 {
		t.Errorf("failing seed: %v, %d users; want boom and 5", err, count())
	}

	// One new file is one pending migration.
	extra := dbtest.Migrations()
	extra["0004_extra.sql"] = &fstest.MapFile{Data: []byte(`SELECT 1`)}
	if err := run(url, folder(extra), seed, "db", "seed"); err == nil || err.Error() != "db: 1 pending migration; run db migrate" {
		t.Errorf("one pending: %v", err)
	}

	// A file changed after it ran, files that do not fit, and a database
	// that cannot open each refuse.
	changed := dbtest.Migrations()
	changed["0003_admin.sql"] = &fstest.MapFile{Data: []byte(`SELECT 1`)}
	if err := run(url, folder(changed), seed, "db", "seed"); !errors.Is(err, db.ErrChanged) {
		t.Errorf("changed: %v; want ErrChanged", err)
	}

	broken := fstest.MapFS{"0001_a.postgres.sql": {Data: []byte(`SELECT 1`)}}
	if err := run(url, folder(broken), seed, "db", "seed"); !errors.Is(err, db.ErrMigrationFiles) {
		t.Errorf("broken files: %v; want ErrMigrationFiles", err)
	}

	if err := run("mysql://x", files, seed, "db", "seed"); !errors.Is(err, db.ErrNoDriver) {
		t.Errorf("no driver: %v; want ErrNoDriver", err)
	}
}
