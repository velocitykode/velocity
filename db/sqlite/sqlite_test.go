package sqlite_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	_ "go.vel.build/velocity/db/sqlite"
	"go.vel.build/velocity/problem"
)

// TestOpen checks the URLs the driver refuses, and the files it cannot open.
func TestOpen(t *testing.T) {
	ctx := t.Context()
	for _, url := range []string{"sqlite://", "sqlite://a.db?mode=ro", "sqlite://a.db#x", "sqlite://file:a.db", "sqlite://bad%zz.db"} {
		if _, err := openCfg(ctx, withURL(url)); !errors.Is(err, db.ErrURL) {
			t.Errorf("%s: %v; want ErrURL", url, err)
		}
	}

	// A file in a missing folder fails.
	if _, err := openCfg(ctx, withURL("sqlite://"+filepath.Join(t.TempDir(), "no", "such", "app.db"))); err == nil {
		t.Error("missing folder: no error")
	}

	// A folder in place of the file makes no file and fails the check.
	if _, err := openCfg(ctx, withURL("sqlite://"+t.TempDir())); err == nil {
		t.Error("a folder: no error")
	}

	// A memory database fails on a done context.
	done, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := openCfg(done, withURL("sqlite://:memory:")); err == nil {
		t.Error("memory on a done context: no error")
	}
}

// TestKind checks that each SQLite constraint error maps to its db error.
func TestKind(t *testing.T) {
	ctx := t.Context()
	d, err := openCfg(ctx, withURL("sqlite://:memory:"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := db.Exec(ctx, d, `CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, n INTEGER CHECK (n > 0), p INTEGER REFERENCES t (id))`); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(ctx, d, `INSERT INTO t (id, name, n) VALUES (1, 'a', 1)`); err != nil {
		t.Fatal(err)
	}

	_, pk := db.Exec(ctx, d, `INSERT INTO t (id, name, n) VALUES (1, 'b', 1)`)
	_, unique := db.Exec(ctx, d, `INSERT INTO t (id, name, n) VALUES (2, 'a', 1)`)
	_, null := db.Exec(ctx, d, `INSERT INTO t (id, name, n) VALUES (3, NULL, 1)`)
	_, check := db.Exec(ctx, d, `INSERT INTO t (id, name, n) VALUES (4, 'd', -1)`)
	_, fk := db.Exec(ctx, d, `INSERT INTO t (id, name, n, p) VALUES (5, 'e', 1, 99)`)
	_, other := db.Exec(ctx, d, `SELEC 1`)
	tests := []struct {
		name  string
		err   error
		want  error
		class *problem.Class
	}{
		{"primary key", pk, db.ErrUnique, problem.Conflict},
		{"unique", unique, db.ErrUnique, problem.Conflict},
		{"not null", null, db.ErrNotNull, problem.Invalid},
		{"check", check, db.ErrCheck, problem.Invalid},
		{"foreign key", fk, db.ErrForeignKey, problem.Conflict},
	}
	for _, tt := range tests {
		if !errors.Is(tt.err, tt.want) || !errors.Is(tt.err, tt.class) {
			t.Errorf("%s: %v; want %v", tt.name, tt.err, tt.want)
		}
	}

	if other == nil || errors.Is(other, db.ErrUnique) {
		t.Errorf("other error: %v", other)
	}

	if d.Engine() != db.SQLite {
		t.Errorf("engine %v, want sqlite", d.Engine())
	}
}

// TestFileMode checks that a new SQLite file and its -wal and -shm files are
// readable by their owner alone, whatever the umask, and that Open leaves
// the mode of a file that exists.
func TestFileMode(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	// A new file, written so the -wal and -shm files exist.
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "app.db")
	d, err := openCfg(ctx, withURL("sqlite://"+path))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := db.Exec(ctx, d, `CREATE TABLE t (n INTEGER)`); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v; want 0600", filepath.Base(p), fi.Mode().Perm(), err)
		}
	}

	// A file that exists keeps its mode.
	kept := filepath.Join(t.TempDir(), "kept.db")
	if err := os.WriteFile(kept, nil, 0o640); err != nil {
		t.Fatal(err)
	}

	k, err := openCfg(ctx, withURL("sqlite://"+kept))
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()

	if fi, err := os.Stat(kept); err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("kept.db: %v, %v; want 0640", fi.Mode().Perm(), err)
	}
}

// TestOpenEscapedPath checks that a SQLite path holding ?, # or % opens
// when the URL writes them %3F, %23 and %25, and that a bad escape fails.
func TestOpenEscapedPath(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "a#b?c")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(dir)
	d, err := openCfg(ctx, withURL("sqlite://"+escaped+"/x%25y.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := db.Exec(ctx, d, `CREATE TABLE t (n INTEGER)`); err != nil {
		t.Fatal(err)
	}

	// The file has the name as written, and it holds the table.
	if _, err := os.Stat(filepath.Join(dir, "x%y.db")); err != nil {
		t.Fatal(err)
	}

	again, err := openCfg(ctx, withURL("sqlite://"+escaped+"/x%25y.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()

	if _, err := db.Query[int64](ctx, again, `SELECT count(*) FROM t`); err != nil {
		t.Errorf("reopened: %v", err)
	}

}

// TestMemory checks that each memory database is its own, shared by the
// connections of its pool, and gone after Close.
func TestMemory(t *testing.T) {
	ctx := t.Context()
	d, err := openCfg(ctx, withURL("sqlite://:memory:"))
	if err != nil {
		t.Fatal(err)
	}

	// Each Open is a new database, shared by every connection of its pool.
	other, err := openCfg(ctx, withURL("sqlite://:memory:"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(ctx, d, `CREATE TABLE t (n INTEGER)`); err != nil {
		t.Fatal(err)
	}

	err = d.Tx(ctx, func(tx *db.Tx) error {
		_, err := db.Exec(ctx, tx, `INSERT INTO t VALUES (1)`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	n, err := db.Query[int64](ctx, d, `SELECT count(*) FROM t`)
	if err != nil || n[0] != 1 {
		t.Fatalf("count %v, %v", n, err)
	}

	if _, err := db.Query[int64](ctx, other, `SELECT count(*) FROM t`); err == nil {
		t.Error("other memory database sees t")
	}

	if err := errors.Join(d.Close(), other.Close()); err != nil {
		t.Fatal(err)
	}
}

// TestPoolBound checks that Open bounds the pool by MaxOpenConns: with one
// connection, a read waits while a transaction holds it. A memory database
// keeps its held connection on top, so one connection still runs a query.
func TestPoolBound(t *testing.T) {
	ctx := t.Context()
	cfg := withURL("sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "bound.db")))
	cfg.MaxOpenConns = 1
	d, err := openCfg(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// A read inside the transaction's hold waits for the one connection.
	err = d.Tx(ctx, func(*db.Tx) error {
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		_, err := db.Query[int64](short, d, `SELECT 1`)

		return err
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("read during a Tx on one connection = %v, want DeadlineExceeded", err)
	}

	// The memory database's held connection does not count.
	cfg.URL = config.NewSecret("sqlite://:memory:")
	m, err := openCfg(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if n, err := db.Query[int64](short, m, `SELECT 1`); err != nil || n[0] != 1 {
		t.Errorf("query on a memory database with one connection = %v, %v", n, err)
	}
}

// TestQueryNoRows checks that a query with no rows gives an empty slice, not
// nil, so it encodes as [] in JSON.
func TestQueryNoRows(t *testing.T) {
	// Open an empty database.
	ctx := t.Context()
	d, err := openCfg(ctx, withURL("sqlite://:memory:"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// Ask for rows that are not there.
	rows, err := db.Query[int64](ctx, d, `SELECT 1 WHERE 1 = 0`)
	if err != nil {
		t.Fatal(err)
	}

	if rows == nil || len(rows) != 0 {
		t.Errorf("rows = %#v, want an empty slice", rows)
	}
}
