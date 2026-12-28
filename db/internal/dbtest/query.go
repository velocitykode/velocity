package dbtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/problem"
)

// item is a row of the items table.
type item struct {
	ID   int64     `db:"id"`
	Name string    `db:"name"`
	Qty  int       `db:"qty"`
	OK   bool      `db:"ok"`
	At   time.Time `db:"at"`
	Data []byte    `db:"data"`
	// Note has no tag, so Query leaves it alone.
	Note string
}

// nullable is a row whose columns may be NULL.
type nullable struct {
	Name *string    `db:"name"`
	Qty  *int64     `db:"qty"`
	OK   *bool      `db:"ok"`
	Seen *time.Time `db:"seen"`
	Data []byte     `db:"data"`
}

// itemsPostgres and itemsSQLite make the items table; only the blob type
// differs.
const (
	itemsPostgres = `CREATE TABLE items (
		id BIGINT PRIMARY KEY,
		name TEXT NOT NULL UNIQUE,
		qty INTEGER NOT NULL CHECK (qty >= 0),
		ok BOOLEAN NOT NULL,
		at TIMESTAMP NOT NULL,
		seen TIMESTAMPTZ,
		data BYTEA,
		parent BIGINT REFERENCES items (id) DEFERRABLE INITIALLY DEFERRED
	)`
	itemsSQLite = `CREATE TABLE items (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL UNIQUE,
		qty INTEGER NOT NULL CHECK (qty >= 0),
		ok BOOLEAN NOT NULL,
		at TIMESTAMP NOT NULL,
		seen TIMESTAMPTZ,
		data BLOB,
		parent INTEGER REFERENCES items (id) DEFERRABLE INITIALLY DEFERRED
	)`
)

// insertItem adds a row to items.
const insertItem = `INSERT INTO items (id, name, qty, ok, at, data) VALUES ($1, $2, $3, $4, $5, $6)`

// at is a time in another zone with nanoseconds, which both engines return
// as the same UTC time to the microsecond.
var at = time.Date(2026, 12, 25, 15, 4, 5, 123456789, time.FixedZone("PKT", 5*3600))

// atUTC is at as both engines return it.
var atUTC = time.Date(2026, 12, 25, 10, 4, 5, 123456000, time.UTC)

// setup makes the items table on d and adds two rows.
func setup(t T, d *db.DB) {
	t.Helper()

	// Engine-specific SQL is two constants, picked by the engine.
	ctx := t.Context()
	_, err := db.Exec(ctx, d, itemsSQLite)
	if d.Engine() == db.Postgres {
		_, err = db.Exec(ctx, d, itemsPostgres)
	}

	if err != nil {
		t.Fatal(err)
	}

	for _, it := range []item{{1, "apple", 3, true, at, []byte{1, 2}, ""}, {2, "pear", 0, false, at, []byte{}, ""}} {
		if _, err := db.Exec(ctx, d, insertItem, it.ID, it.Name, it.Qty, it.OK, it.At, it.Data); err != nil {
			t.Fatal(err)
		}
	}
}

func testQueryStruct(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)

		got, err := db.Query[item](t.Context(), d, `SELECT id, name, qty, ok, at, data FROM items ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}

		// The rows match, their times in UTC.
		want := []item{{1, "apple", 3, true, atUTC, []byte{1, 2}, ""}, {2, "pear", 0, false, atUTC, []byte{}, ""}}
		if !slices.EqualFunc(got, want, equalItem) || got[0].At.Location() != time.UTC {
			t.Fatalf("got %+v, want %+v in UTC", got, want)
		}
	})
}

// equalItem reports whether a and b hold the same values.
func equalItem(a, b item) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Qty == b.Qty && a.OK == b.OK && a.At.Equal(b.At) &&
		slices.Equal(a.Data, b.Data) && (a.Data == nil) == (b.Data == nil) && a.Note == b.Note
}

func testQuerySubsetAnyOrder(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)

		got, err := db.Query[item](t.Context(), d, `SELECT qty, name FROM items WHERE id = $1`, 1)
		if err != nil {
			t.Fatal(err)
		}

		if len(got) != 1 || got[0].Name != "apple" || got[0].Qty != 3 || got[0].ID != 0 {
			t.Fatalf("got %+v", got)
		}
	})
}

func testQueryNoRows(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)

		got, err := db.Query[item](t.Context(), d, `SELECT id FROM items WHERE id = $1`, 99)
		if err != nil || len(got) != 0 {
			t.Fatalf("got %v, %v; want no rows and no error", got, err)
		}
	})
}

func testQueryColumns(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)
		ctx := t.Context()

		// A column with no field.
		_, err := db.Query[item](ctx, d, `SELECT id, parent FROM items`)
		if !errors.Is(err, db.ErrColumns) || !strings.Contains(err.Error(), `"parent"`) {
			t.Errorf("column with no field: %v", err)
		}

		// The same column twice.
		_, err = db.Query[item](ctx, d, `SELECT id, id FROM items`)
		if !errors.Is(err, db.ErrColumns) || !strings.Contains(err.Error(), "twice") {
			t.Errorf("column twice: %v", err)
		}

		// Two columns for a single value.
		_, err = db.Query[int64](ctx, d, `SELECT id, qty FROM items`)
		if !errors.Is(err, db.ErrColumns) {
			t.Errorf("two columns for a value: %v", err)
		}
	})
}

func testQueryNullable(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)
		ctx := t.Context()

		// NULLs come back as nil.
		got, err := db.Query[nullable](ctx, d, `SELECT NULL AS name, NULL AS qty, NULL AS ok, seen, NULL AS data FROM items WHERE id = 1`)
		if err != nil {
			t.Fatal(err)
		}

		if n := got[0]; n.Name != nil || n.Qty != nil || n.OK != nil || n.Seen != nil || n.Data != nil {
			t.Fatalf("got %+v, want all nil", n)
		}

		// Values come back behind pointers.
		if _, err := db.Exec(ctx, d, `UPDATE items SET seen = $1 WHERE id = $2`, &at, 1); err != nil {
			t.Fatal(err)
		}

		got, err = db.Query[nullable](ctx, d, `SELECT name, qty, ok, seen, data FROM items WHERE id = 1`)
		if err != nil {
			t.Fatal(err)
		}

		n := got[0]
		if *n.Name != "apple" || *n.Qty != 3 || !*n.OK || !n.Seen.Equal(atUTC) || n.Seen.Location() != time.UTC {
			t.Fatalf("got %+v", n)
		}

		// A nil *time.Time argument stores NULL.
		if _, err := db.Exec(ctx, d, `UPDATE items SET seen = $1 WHERE id = $2`, (*time.Time)(nil), 1); err != nil {
			t.Fatal(err)
		}

		seen, err := db.Query[*time.Time](ctx, d, `SELECT seen FROM items WHERE id = 1`)
		if err != nil || seen[0] != nil {
			t.Fatalf("got %v, %v; want nil", seen, err)
		}
	})
}

func testQueryValues(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)
		ctx := t.Context()

		// One column reads as a slice of values.
		names, err := db.Query[string](ctx, d, `SELECT name FROM items ORDER BY id DESC`)
		if err != nil || !slices.Equal(names, []string{"pear", "apple"}) {
			t.Errorf("names %v, %v", names, err)
		}

		oks, err := db.Query[bool](ctx, d, `SELECT ok FROM items ORDER BY id`)
		if err != nil || !slices.Equal(oks, []bool{true, false}) {
			t.Errorf("oks %v, %v", oks, err)
		}

		count, err := db.Query[int64](ctx, d, `SELECT count(*) FROM items`)
		if err != nil || !slices.Equal(count, []int64{2}) {
			t.Errorf("count %v, %v", count, err)
		}

		times, err := db.Query[time.Time](ctx, d, `SELECT at FROM items WHERE id = 1`)
		if err != nil || !times[0].Equal(atUTC) || times[0].Location() != time.UTC {
			t.Errorf("times %v, %v", times, err)
		}
	})
}

func testQueryScanError(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)

		_, err := db.Query[int](t.Context(), d, `SELECT name FROM items`)
		if err == nil {
			t.Fatal("text into int: no error")
		}
	})
}

func testQuerySQLError(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		_, err := db.Query[int](t.Context(), d, `SELEC 1`)
		if err == nil {
			t.Fatal("bad SQL: no error")
		}

		_, err = db.Exec(t.Context(), d, `SELEC 1`)
		if err == nil {
			t.Fatal("bad SQL: no error")
		}
	})
}

// stamps is embedded in row types.
type stamps struct {
	At time.Time `db:"at"`
}

// withStamps embeds stamps, so its at column fills At.
type withStamps struct {
	stamps
	ID   int64  `db:"id"`
	Skip string `db:"-"`
}

func testQueryEmbedded(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)

		got, err := db.Query[withStamps](t.Context(), d, `SELECT id, at FROM items WHERE id = 1`)
		if err != nil || got[0].ID != 1 || !got[0].At.Equal(atUTC) {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
}

func testExec(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)

		n, err := db.Exec(t.Context(), d, `UPDATE items SET qty = qty + 1`)
		if err != nil || n != 2 {
			t.Fatalf("got %d, %v; want 2", n, err)
		}
	})
}

func testErrors(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)
		ctx := t.Context()

		cases := []struct {
			name  string
			err   error
			want  error
			class *problem.Class
		}{
			{"primary key", execErr(db.Exec(ctx, d, `INSERT INTO items (id, name, qty, ok, at) VALUES (1, 'x', 1, TRUE, $1)`, at)), db.ErrUnique, problem.Conflict},
			{"unique", execErr(db.Exec(ctx, d, `INSERT INTO items (id, name, qty, ok, at) VALUES (3, 'apple', 1, TRUE, $1)`, at)), db.ErrUnique, problem.Conflict},
			{"not null", execErr(db.Exec(ctx, d, `INSERT INTO items (id, name, qty, ok, at) VALUES (3, NULL, 1, TRUE, $1)`, at)), db.ErrNotNull, problem.Invalid},
			{"check", execErr(db.Exec(ctx, d, `UPDATE items SET qty = -1 WHERE id = $1`, 1)), db.ErrCheck, problem.Invalid},
			{"query", queryErr(db.Query[int64](ctx, d, `INSERT INTO items (id, name, qty, ok, at) VALUES (1, 'x', 1, TRUE, $1) RETURNING id`, at)), db.ErrUnique, problem.Conflict},
		}
		for _, c := range cases {
			if !errors.Is(c.err, c.want) || !errors.Is(c.err, c.class) {
				t.Errorf("%s: %v; want %v and %v", c.name, c.err, c.want, c.class)
			}
		}

		// The foreign key is deferred, so the commit fails.
		err := d.Tx(ctx, func(tx *db.Tx) error {
			_, err := db.Exec(ctx, tx, `UPDATE items SET parent = 99 WHERE id = 1`)
			return err
		})
		if !errors.Is(err, db.ErrForeignKey) || !errors.Is(err, problem.Conflict) {
			t.Errorf("foreign key: %v", err)
		}
	})
}

// execErr returns only the error of an Exec.
func execErr(_ int64, err error) error { return err }

// queryErr returns only the error of a Query.
func queryErr(_ []int64, err error) error { return err }

func testTx(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)
		ctx := t.Context()
		count := func() int64 {
			n, err := db.Query[int64](ctx, d, `SELECT count(*) FROM items`)
			if err != nil {
				t.Fatal(err)
			}

			return n[0]
		}

		// Commit.
		err := d.Tx(ctx, func(tx *db.Tx) error {
			if tx.Engine() != d.Engine() {
				t.Errorf("tx engine %v, want %v", tx.Engine(), d.Engine())
			}

			_, err := db.Exec(ctx, tx, insertItem, 3, "plum", 1, true, at, nil)
			return err
		})
		if err != nil || count() != 3 {
			t.Fatalf("commit: %v, %d rows", err, count())
		}

		// Roll back on an error, which comes back as it is.
		boom := errors.New("boom")
		err = d.Tx(ctx, func(tx *db.Tx) error {
			if _, err := db.Exec(ctx, tx, insertItem, 4, "fig", 1, true, at, nil); err != nil {
				return err
			}

			return boom
		})
		if !errors.Is(err, boom) || count() != 3 {
			t.Fatalf("error: %v, %d rows", err, count())
		}

		// Roll back on a panic, which goes on.
		func() {
			defer func() {
				if r := recover(); r != "panic in tx" {
					t.Errorf("recovered %v", r)
				}
			}()

			_ = d.Tx(ctx, func(tx *db.Tx) error {
				if _, err := db.Exec(ctx, tx, insertItem, 4, "fig", 1, true, at, nil); err != nil {
					return err
				}

				panic("panic in tx")
			})
		}()

		if count() != 3 {
			t.Fatalf("panic: %d rows, want 3", count())
		}

		// A Query in the transaction sees its own rows.
		_ = d.Tx(ctx, func(tx *db.Tx) error {
			_, err := db.Exec(ctx, tx, insertItem, 5, "kiwi", 1, true, at, nil)
			n, qerr := db.Query[int64](ctx, tx, `SELECT count(*) FROM items`)
			if err != nil || qerr != nil || n[0] != 4 {
				t.Errorf("in tx: %v, %v, %v", err, qerr, n)
			}

			return boom
		})

		// AfterCommit runs after a commit, in order, and never on a
		// rollback.
		var ran []string
		add := func(s string) func() { return func() { ran = append(ran, s) } }
		_ = d.Tx(ctx, func(tx *db.Tx) error {
			tx.AfterCommit(add("a"))
			tx.AfterCommit(func() { ran = append(ran, "b"+fmt.Sprint(count())) })
			_, err := db.Exec(ctx, tx, insertItem, 6, "lime", 1, true, at, nil)
			if len(ran) != 0 || err != nil {
				t.Errorf("before the commit: AfterCommit ran %v, insert %v", ran, err)
			}

			return err
		})
		_ = d.Tx(ctx, func(tx *db.Tx) error {
			tx.AfterCommit(add("rolled back"))
			return boom
		})
		if fmt.Sprint(ran) != "[a b4]" {
			t.Fatalf("AfterCommit ran %v", ran)
		}

		func() {
			defer func() {
				if recover() == nil {
					t.Error("AfterCommit(nil) did not panic")
				}
			}()

			_ = d.Tx(ctx, func(tx *db.Tx) error {
				tx.AfterCommit(nil)
				return nil
			})
		}()
	})
}

func testTxCanceled(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		// Begin fails on a done context, and the same func commits on a
		// live one.
		done, cancel := context.WithCancel(t.Context())
		cancel()
		errDone := d.Tx(done, commit)
		errLive := d.Tx(t.Context(), commit)
		if !errors.Is(errDone, context.Canceled) || errLive != nil {
			t.Errorf("begin: %v on a done context, %v on a live one", errDone, errLive)
		}

		// A context done inside the transaction ends it; the rollback after
		// adds no error of its own.
		ctx, cancel := context.WithCancel(t.Context())
		err := d.Tx(ctx, func(tx *db.Tx) error {
			cancel()
			time.Sleep(10 * time.Millisecond)
			_, err := db.Exec(ctx, tx, `SELECT 1`)
			return err
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("inside: %v", err)
		}
	})
}

// commit is a transaction that does nothing, so it commits.
func commit(*db.Tx) error { return nil }

func testTxConcurrent(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		setup(t, d)
		ctx := t.Context()

		// Writers wait in turn for the lock instead of failing.
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Go(func() {
				errs[i] = d.Tx(ctx, func(tx *db.Tx) error {
					_, err := db.Exec(ctx, tx, `UPDATE items SET qty = qty + 1 WHERE id = 1`)
					return err
				})
			})
		}

		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}

		qty, err := db.Query[int64](ctx, d, `SELECT qty FROM items WHERE id = 1`)
		if err != nil || qty[0] != 11 {
			t.Fatalf("qty %v, %v; want 11", qty, err)
		}
	})
}

// testPlaceholders proves $N binds by its number on both engines, so SQLite
// needs no rewrite: out of order, repeated, and left alone in quotes and
// comments.
func testPlaceholders(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		ctx := t.Context()
		cases := []struct {
			name string
			res  result
			want []string
		}{
			{"out of order", res(db.Query[pair](ctx, d, `SELECT CAST($2 AS TEXT) AS b, CAST($1 AS TEXT) AS a`, "one", "two")), []string{"two", "one"}},
			{"repeated", res(db.Query[pair](ctx, d, `SELECT CAST($1 AS TEXT) AS b, CAST($1 AS TEXT) AS a`, "one")), []string{"one", "one"}},
			{"in quotes", res(db.Query[pair](ctx, d, `SELECT '$2' AS b, CAST($1 AS TEXT) AS a`, "one")), []string{"$2", "one"}},
			{"in comments", res(db.Query[pair](ctx, d, `SELECT /* $2 */ CAST($1 AS TEXT) AS b, 'x' AS a -- $3
`, "one")), []string{"one", "x"}},
			{"a gap", res(db.Query[pair](ctx, d, `SELECT CAST($3 AS TEXT) AS b, CAST($1 AS TEXT) AS a`, "one", "two", "three")), nil},
		}
		for _, c := range cases {
			got, err := c.res.got, c.res.err
			switch {
			case c.want == nil && d.Engine() == db.SQLite:
				// SQLite leaves $2 unbound; Postgres refuses it.
				if err != nil || got[0].B != "three" || got[0].A != "one" {
					t.Errorf("%s: %+v, %v", c.name, got, err)
				}
			case c.want == nil:
				if err == nil {
					t.Errorf("%s: no error for an unused $2", c.name)
				}
			case err != nil || got[0].B != c.want[0] || got[0].A != c.want[1]:
				t.Errorf("%s: %+v, %v; want %v", c.name, got, err, c.want)
			}
		}
	})
}

// result is what a Query of pairs returned.
type result struct {
	got []pair
	err error
}

// res packs a Query's results.
func res(got []pair, err error) result { return result{got, err} }

// pair is a row of two text columns.
type pair struct {
	B string `db:"b"`
	A string `db:"a"`
}

// testEngine checks that each DB names its engine.
func testEngine(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		if want := t.Name()[strings.LastIndex(t.Name(), "/")+1:]; d.Engine().String() != want {
			t.Errorf("engine %v, want %s", d.Engine(), want)
		}
	})
}

// secret is an argument no engine can bind, which a driver may print.
type secret struct{ Token string }

// testErrorValues checks that an error's text never holds a value: a row
// value that does not scan, an argument the server cannot read, and one the
// driver cannot encode.
func testErrorValues(t T, each EachT) {
	each(t, func(t T, d *db.DB) {
		ctx := t.Context()
		var errs []error
		_, err := db.Query[int](ctx, d, `SELECT 'hunter2-row'`)
		errs = append(errs, err)
		_, err = db.Query[int](ctx, d, `SELECT CAST($1 AS INTEGER) + 1`, "hunter2-arg")
		if d.Engine() == db.Postgres {
			errs = append(errs, err)
		}

		_, err = db.Exec(ctx, d, `SELECT $1`, secret{Token: "hunter2-struct"})
		errs = append(errs, err)
		for i, err := range errs {
			if err == nil || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("case %d: %v, want an error without the value", i, err)
			}
		}
	})
}
