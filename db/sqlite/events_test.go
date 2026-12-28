package sqlite_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/testkit"
)

// TestEvents checks the db events: Statement before each statement with
// Writes, a read-only guard that stops writes and comes back from the call,
// MigrationFile before each file, a guard that stops Migrate, and StatementRan,
// StatementFailed and MigrationRan after, with the SQL cleaned.
func TestEvents(t *testing.T) {
	d, err := dbOpen(t.Context(), "sqlite://:memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// A guard that refuses writes once readOnly is set, and a file named
	// 0002_* is refused.
	readOnly := false
	errReadOnly := errors.New("read only")
	var stmts []db.Statement
	var files []db.MigrationFile
	var ran testkit.Got[db.StatementRan]
	var failed testkit.Got[db.StatementFailed]
	var migrated testkit.Got[db.MigrationRan]
	stop := testkit.Events(t,
		event.Before(func(_ context.Context, s db.Statement) error {
			stmts = append(stmts, s)
			if readOnly && s.Writes {
				return errReadOnly
			}

			return nil
		}),
		event.Before(func(_ context.Context, f db.MigrationFile) error {
			files = append(files, f)
			if strings.HasPrefix(f.Name, "0002") {
				return errReadOnly
			}

			return nil
		}),
		ran.Listener(), failed.Listener(), migrated.Listener(),
	)

	ctx := t.Context()
	fsys := fstest.MapFS{"0001_items.sql": {Data: []byte("CREATE TABLE items (id INTEGER, name TEXT)")}}
	if _, err := db.Migrate(ctx, d, fsys); err != nil {
		t.Fatal(err)
	}

	fsys["0002_more.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE more (id INTEGER)")}
	if _, err := db.Migrate(ctx, d, fsys); !errors.Is(err, errReadOnly) {
		t.Fatalf("Migrate = %v, want read only", err)
	}

	db.Exec(ctx, d, `INSERT INTO items (id, name) VALUES ($1, 'fixed')`, 7)
	db.Query[int64](ctx, d, `SELECT id FROM items WHERE id > 3`)
	db.Query[int64](ctx, d, `SELECT id AS [a'] FROM items WHERE name = 'fixed'`)
	db.Query[int64](ctx, d, `SELECT nope FROM nowhere`)

	readOnly = true
	if _, err := db.Exec(ctx, d, `DELETE FROM items`); err != errReadOnly {
		t.Fatalf("Exec = %v, want read only", err)
	}

	if _, err := db.Query[int64](ctx, d, `INSERT INTO items (id) VALUES (8) RETURNING id`); err != errReadOnly {
		t.Fatalf("Query = %v, want read only", err)
	}

	if ids, err := db.Query[int64](ctx, d, `SELECT id FROM items`); err != nil || len(ids) != 1 {
		t.Fatalf("read = %v, %v", ids, err)
	}
	stop()

	// The guard saw every statement as written, with Writes.
	var writes, reads int
	for _, s := range stmts {
		if s.SQL == `INSERT INTO items (id, name) VALUES ($1, 'fixed')` && !s.Writes || s.SQL == `SELECT id FROM items` && s.Writes {
			t.Fatalf("statement %+v", s)
		}

		if s.Writes {
			writes++
		} else {
			reads++
		}
	}

	if writes == 0 || reads == 0 || len(files) != 2 || files[0].SQL != "CREATE TABLE items (id INTEGER, name TEXT)" || files[1].Name != "0002_more.sql" {
		t.Fatalf("writes %d reads %d files %+v", writes, reads, files)
	}

	// The after events carry the cleaned SQL, never the values.
	sawInsert := false
	for _, e := range ran.List() {
		if e.Engine != "sqlite" || strings.Contains(e.SQL, "fixed") {
			t.Fatalf("ran %+v", e)
		}

		sawInsert = sawInsert || e.SQL == "INSERT INTO items (id, name) VALUES ($1, ?)"
	}

	f := failed.List()
	m := migrated.List()
	if !sawInsert || len(f) != 1 || f[0].SQL != "SELECT nope FROM nowhere" || f[0].Error != "error" || len(m) != 1 || m[0].Name != "0001_items.sql" {
		t.Fatalf("insert %v, failed %+v, migrated %+v", sawInsert, f, m)
	}
}
