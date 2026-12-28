package sqlite_test

import (
	"testing"
	"testing/fstest"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/span"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/trace"
)

// byText returns the span of the statement text, or fails t.
func byText(t *testing.T, spans []trace.SpanData, text string) trace.SpanData {
	t.Helper()
	for _, sd := range spans {
		if testkit.Attr(sd, "db.query.text").String() == text {
			return sd
		}
	}

	t.Fatalf("no span for %q", text)

	return trace.SpanData{}
}

// TestTrace checks that each statement inside a trace is a span: its
// operation, engine and cleaned text, failed when it fails, a migration file
// included.
func TestTrace(t *testing.T) {
	d, err := dbOpen(t.Context(), "sqlite://:memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// A command's trace around a migration, a write, a read and a failure.
	tr, spans := testkit.Tracer(t)
	sink := span.SinkOf(tr)
	ctx, rec := sink.Start(t.Context(), span.Command, "", "")
	rec.Name = "cmd"

	fsys := fstest.MapFS{"0001_items.sql": {Data: []byte("CREATE TABLE items (id INTEGER, name TEXT)")}}
	if _, err := db.Migrate(ctx, d, fsys); err != nil {
		t.Fatal(err)
	}

	db.Exec(ctx, d, `INSERT INTO items (id, name) VALUES ($1, 'fixed')`, 7)
	db.Query[int64](ctx, d, `SELECT id FROM items WHERE id > 3`)
	db.Query[int64](ctx, d, `SELECT id AS [a'] FROM items WHERE name = 'fixed'`)
	db.Query[int64](ctx, d, `SELECT nope FROM nowhere`)
	db.Exec(ctx, d, `INSERT INTO nowhere VALUES (1)`)
	sink.Finish(rec, 0, 0)

	got := spans.Wait(t, tr)
	create := byText(t, got, "CREATE TABLE items (id INTEGER, name TEXT)")
	if create.Name != "CREATE" || testkit.Attr(create, "db.system.name").String() != "sqlite" {
		t.Fatalf("create = %+v", create)
	}

	var texts []string
	failed := 0
	for _, sd := range got[1:] {
		texts = append(texts, testkit.Attr(sd, "db.query.text").String())
		if sd.Failed {
			failed++
		}
	}

	for _, want := range []string{"INSERT INTO items (id, name) VALUES ($1, ?)", "SELECT id FROM items WHERE id > ?", "SELECT id AS ?"} {
		found := false
		for _, s := range texts {
			found = found || s == want
		}

		if !found {
			t.Errorf("no span %q in %q", want, texts)
		}
	}

	if failed != 2 {
		t.Fatalf("failed spans = %d, want 2", failed)
	}
}

// TestTraceMigrationFails checks that a failing migration file is a failed
// span.
func TestTraceMigrationFails(t *testing.T) {
	d, err := dbOpen(t.Context(), "sqlite://:memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	tr, spans := testkit.Tracer(t)
	sink := span.SinkOf(tr)
	ctx, rec := sink.Start(t.Context(), span.Command, "", "")
	if _, err := db.Migrate(ctx, d, fstest.MapFS{"0001_bad.sql": {Data: []byte("CREATE nonsense")}}); err == nil {
		t.Fatal("bad migration ran")
	}

	sink.Finish(rec, 0, span.CodeOf(err))
	if !byText(t, spans.Wait(t, tr), "CREATE nonsense").Failed {
		t.Fatal("failed migration span not marked")
	}
}
