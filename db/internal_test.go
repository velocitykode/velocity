package db

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

// TestTxStatement checks which statements txStatement finds, and that it
// skips strings, names, comments and routine bodies.
func TestTxStatement(t *testing.T) {
	found := map[string]string{
		"BEGIN":                                 "BEGIN 1",
		"commit;":                               "COMMIT 1",
		"CREATE TABLE a (id INTEGER);\nCOMMIT;": "COMMIT 2",
		"SELECT 1; start transaction":           "START 1",
		"SELECT 1;\n\nEND TRANSACTION":          "END 3",
		"SAVEPOINT a; RELEASE a":                "SAVEPOINT 1",
		"SELECT 1; ROLLBACK":                    "ROLLBACK 1",
		"SELECT 1; ABORT":                       "ABORT 1",
		"/* note\n */ COMMIT":                   "COMMIT 2",
		"-- note\nCOMMIT":                       "COMMIT 2",
		"SELECT 'it''s'; COMMIT":                "COMMIT 1",
		"SELECT E'it\\'s;'; COMMIT":             "COMMIT 1",
		"SELECT $$a$$; COMMIT":                  "COMMIT 1",
		"SELECT $x$a$x$, $1; COMMIT":            "COMMIT 1",
		"SELECT [a b], `c`; COMMIT":             "COMMIT 1",
		"SELECT \"x\"\"y\"; COMMIT":             "COMMIT 1",
		"CREATE TRIGGER t AFTER INSERT ON a BEGIN SELECT 1; END; COMMIT": "COMMIT 1",
		"/* a /* nested */ b */ COMMIT":                                  "COMMIT 1",
	}
	for sql, want := range found {
		w, line, ok := txStatement(sql, Postgres)
		if got := fmt.Sprintf("%s %d", w, line); !ok || got != want {
			t.Errorf("%q: %q, %v; want %q", sql, got, ok, want)
		}
	}

	clean := []string{
		"SELECT 'COMMIT'",
		"SELECT 1 -- ; COMMIT",
		"SELECT 1 /* ; COMMIT */",
		`SELECT "begin" FROM t`,
		"SELECT E'\\'; COMMIT'",
		"CREATE FUNCTION f() RETURNS void AS $body$ BEGIN COMMIT; END $body$ LANGUAGE plpgsql",
		"CREATE TRIGGER t AFTER INSERT ON a BEGIN UPDATE b SET n = CASE WHEN new.x THEN 1 ELSE 0 END; DELETE FROM c; END;",
		"CREATE FUNCTION one() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1; SELECT 2; END; SELECT 3",
		"UPDATE t SET x = CASE WHEN a THEN 1 END",
		"SELECT [unclosed",
		"SELECT 'unclosed",
		"SELECT $$unclosed",
		"/* unclosed",
		"SELECT $ 1, a$b",
		"-- only a comment",
		"SELECT $abc",
	}
	for _, sql := range clean {
		if w, line, ok := txStatement(sql, Postgres); ok {
			t.Errorf("%q: found %s at line %d", sql, w, line)
		}
	}

	// SQLite ends a comment at its first */ and runs what follows; Postgres
	// nests comments, so there it is all one unclosed comment.
	nested := "/* a /* b */ COMMIT; /* */"
	if w, line, ok := txStatement(nested, SQLite); !ok || w != "COMMIT" || line != 1 {
		t.Errorf("SQLite %q: %q %d %v, want COMMIT 1", nested, w, line, ok)
	}

	if w, _, ok := txStatement(nested, Postgres); ok {
		t.Errorf("Postgres %q: found %s", nested, w)
	}
}

// engineDriver is a driver that only names its engine.
type engineDriver struct{ Driver }

// Engine returns SQLite.
func (engineDriver) Engine() Engine { return SQLite }

// TestConnEngine checks that a migration connection names its driver's
// engine.
func TestConnEngine(t *testing.T) {
	if e := (&connQ{on{driver: engineDriver{}}}).Engine(); e != SQLite {
		t.Errorf("engine %v, want sqlite", e)
	}
}

// TestInsertShape checks the first word, RETURNING, the highest
// placeholder and the first number it skips, skipping strings, quoted names
// and comments.
func TestInsertShape(t *testing.T) {
	for _, tt := range []struct {
		sql       string
		first     string
		returning bool
		high, gap int
	}{
		{`insert into t (a, b) values ($1, $2) returning id`, "INSERT", true, 2, 0},
		{`INSERT INTO t (a, b) VALUES ($2, $1, $2) RETURNING *`, "INSERT", true, 2, 0},
		{`INSERT INTO t (a) VALUES ($10) RETURNING *`, "INSERT", true, 10, 1},
		{`INSERT INTO t (a, b, c) VALUES ($1, $3, $5) RETURNING *`, "INSERT", true, 5, 2},
		{"-- note $9\nINSERT INTO t VALUES ($1, '$7', \"$8\", `$6`) /* $5 RETURNING */", "INSERT", false, 1, 0},
		{`INSERT INTO t VALUES ($1, $tag$ $4 $tag$, E'\'$3') RETURNING "returning"`, "INSERT", true, 1, 0},
		{`INSERT INTO t VALUES ($ , $2) RETURNING id`, "INSERT", true, 2, 1},
		{`SELECT $3`, "SELECT", false, 3, 1},
		{``, "", false, 0, 0},
	} {
		first, returning, high, gap := insertShape(tt.sql)
		if first != tt.first || returning != tt.returning || high != tt.high || gap != tt.gap {
			t.Errorf("%q: %q, %v, %d, %d; want %q, %v, %d, %d", tt.sql, first, returning, high, gap, tt.first, tt.returning, tt.high, tt.gap)
		}
	}
}

// TestLoadFileCap checks that a migration file over 16 MiB is refused,
// naming it.
func TestLoadFileCap(t *testing.T) {
	at := fstest.MapFS{"0001_a.sql": {Data: bytes.Repeat([]byte(" "), 16<<20)}}
	if _, err := load(at, SQLite); err != nil {
		t.Errorf("16 MiB file = %v, want nil", err)
	}

	over := fstest.MapFS{"0001_a.sql": {Data: bytes.Repeat([]byte(" "), 16<<20+1)}}
	if _, err := load(over, SQLite); !errors.Is(err, ErrMigrationFiles) || !strings.Contains(err.Error(), "0001_a.sql is over 16 MiB") {
		t.Errorf("file over 16 MiB = %v, want ErrMigrationFiles naming it", err)
	}
}

// TestCutValues checks which parts of a driver's error text go, and that
// the driver's error stays reachable.
func TestCutValues(t *testing.T) {
	for in, want := range map[string]string{
		`ERROR: invalid input syntax for type uuid: "hunter2" (SQLSTATE 22P02)`:                                                              `ERROR: invalid input syntax for type uuid: "?" (SQLSTATE 22P02)`,
		`converting driver.Value type string ("a"b"c") to a int: invalid syntax`:                                                             `converting driver.Value type string ("?") to a int: invalid syntax`,
		`failed to encode args[0]: unable to encode main.tok{Token:"hunter2"} into binary format for int4 (OID 23): cannot find encode plan`: `failed to encode args[0]: unable to encode ? into binary format for int4 (OID 23): ?`,
		`unable to encode []byte{0x68, 0x75} into binary format for int4 (OID 23)`:                                                           `unable to encode ? into binary format for int4 (OID 23)`,
		`unable to encode main.tok{Token:"a into hunter2"} into binary format for int4 (OID 23)`:                                             `unable to encode ? into binary format for int4 (OID 23)`,
		`unable to encode 2147483648 into binary format for int4 (OID 23): 2147483648 is greater than maximum value for int4`:                `unable to encode ? into binary format for int4 (OID 23): ?`,
		`unable to encode hunter2 into text format for text (OID 25)`:                                                                        `unable to encode ? into text format for text (OID 25)`,
		`unable to encode hunter2 with no suffix`:                                                                                            `unable to encode ?`,
		`unable to encode hunter2 into text format for text`:                                                                                 `unable to encode ?`,
		`unable to encode hunter2 into text format for text (OID x)`:                                                                         `unable to encode ?`,
		`unable to encode hunter2 into text format for text (OID 25`:                                                                         `unable to encode ?`,
		`unable to encode hunter2 into text format for text (OID 25 hunter2`:                                                                 `unable to encode ?`,
		`bad "hunter2`: `bad "?"`,
	} {
		err := cutValues(errors.New(in))
		if err.Error() != want || errors.Unwrap(err) == nil || errors.Unwrap(err).Error() != in {
			t.Errorf("cutValues(%q) = %q, want %q with the original inside", in, err, want)
		}
	}

	// A scan error keeps its column index and drops the column name and a
	// driver's cause, which can print the value unquoted.
	for in, want := range map[string]string{
		`sql: Scan error on column index 0, name "?": sql/driver: couldn't convert 424242 into type bool`:                               `sql: Scan error on column index 0: the value does not fit its field`,
		`sql: Scan error on column index 3, name "'hunter2'": converting driver.Value type string ("hunter2") to a int: invalid syntax`: `sql: Scan error on column index 3: the value does not fit its field`,
	} {
		if got := cutValues(errors.New(in)); got.Error() != want || errors.Unwrap(got).Error() != in {
			t.Errorf("cutValues(%q) = %q, want %q", in, got, want)
		}
	}

	// db's own cause stays, its quoted value cut.
	own := fmt.Errorf(`sql: Scan error on column index 1, name "at": %w`, errors.New(`db: "hunter2" is not a time`))
	if got := cutValues(own).Error(); got != `sql: Scan error on column index 1: db: "?" is not a time` {
		t.Errorf("cutValues(db's own cause) = %q", got)
	}

	// The cut of an encode error ends at the last suffix, so a value that
	// holds a suffix of its own is gone with it.
	in := `unable to encode a into text format for text (OID 25)SECRET into binary format for int4 (OID 23)`
	if got := cutValues(errors.New(in)).Error(); got != `unable to encode ? into binary format for int4 (OID 23)` {
		t.Errorf("cutValues(value with a suffix) = %q", got)
	}

	for _, text := range []string{"db: closed"} {
		if plain := errors.New(text); cutValues(plain) != plain {
			t.Errorf("%q, without values, was wrapped", text)
		}
	}
}
