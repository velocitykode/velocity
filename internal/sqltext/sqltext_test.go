package sqltext

import (
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
)

// TestCleanSQL checks that literals become ?, comments go, space runs
// become one, and names, placeholders and quoted names stay.
func TestCleanSQL(t *testing.T) {
	type opText struct{ Op, Text string }
	cases := map[string]opText{
		"SELECT * FROM t WHERE id = 42 AND x = 'it''s' AND y = $1":    {"SELECT", "SELECT * FROM t WHERE id = ? AND x = ? AND y = $1"},
		"  insert into \"Users\" (a1, b)\n\tvalues (3.5e2, E'a\\'b')": {"INSERT", "insert into \"Users\" (a1, b) values (?, E?)"},
		"SELECT `x` -- note\nFROM t /* a /* nested */ c */ LIMIT 10":  {"SELECT", "SELECT `x` FROM t LIMIT ?"},
		"DO $body$ BEGIN 1; END $body$":                               {"DO", "DO ?"},
		"SELECT $$ open":                                              {"SELECT", "SELECT ?"},
		"SELECT 'open":                                                {"SELECT", "SELECT ?"},
		"SELECT 1 /* open":                                            {"SELECT", "SELECT ?"},
		"SELECT 1 -- end":                                             {"SELECT", "SELECT ?"},
		"SELECT $a":                                                   {"SELECT", "SELECT $a"},
		"SELECT $_1x$ y $_1x$":                                        {"SELECT", "SELECT ?"},
		"SELECT $1x":                                                  {"SELECT", "SELECT $1x"},
		"":                                                            {"", ""},
	}
	for in, want := range cases {
		if got := Clean(in, "postgres"); (opText{got.Op, got.Text}) != want {
			t.Errorf("Clean(%q) = %+v, want %+v", in, got, want)
		}
	}

	// Long text is cut.
	long := Clean("SELECT "+strings.Repeat("a, ", maxLen), "sqlite")
	if len(long.Text) != maxLen+3 || !strings.HasSuffix(long.Text, "...") {
		t.Fatalf("long text is %d bytes", len(long.Text))
	}
}

// TestCache checks that a Cache keeps each statement, up to its cap, and
// takes many goroutines at once.
func TestCache(t *testing.T) {
	var c Cache
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { c.Clean("SELECT 1", "sqlite") })
	}
	wg.Wait()

	if c.Clean("SELECT 1", "sqlite").Text != "SELECT ?" {
		t.Fatal("statement not cleaned")
	}

	c.n.Store(maxStatements)
	for range 10 {
		c.Clean("SELECT 2", "sqlite")
	}

	if _, ok := c.m.Load(Key{"SELECT 2", "sqlite"}); ok {
		t.Fatal("cache grew past its cap")
	}

	// A full cache stops counting, so its count never wraps.
	if n := c.n.Load(); n != maxStatements {
		t.Fatalf("count = %d, want it to stay %d", n, maxStatements)
	}
}

// TestCleanQuotes checks that a value stays hidden beside each way an engine
// quotes a name, a string or a comment. Where the quotes can be read in more
// than one way, the rest of the statement is hidden.
func TestCleanQuotes(t *testing.T) {
	for _, c := range []struct{ engine, in, want string }{
		// SQLite reads [ ] as a name, up to the first ].
		{"sqlite", "SELECT * FROM t WHERE [a'] = 'hush'", "SELECT * FROM t WHERE ?"},
		{"sqlite", `SELECT * FROM t WHERE [a"] = 'hush' AND "b" = 'hush'`, "SELECT * FROM t WHERE ?"},
		{"sqlite", "SELECT [a`] FROM t WHERE `b` = 'hush'", "SELECT ?"},
		{"sqlite", "SELECT [a/*] FROM t WHERE b = ' */ hush'", "SELECT ?"},
		{"sqlite", "SELECT [a--], 'x\nhush'", "SELECT ?"},
		{"sqlite", "SELECT [a$b$], ' $b$ hush'", "SELECT [a$b$], ?"},
		{"sqlite", "SELECT a FROM t WHERE a = ANY(ARRAY['hush'])", "SELECT a FROM t WHERE a = ANY(ARRAY?"},
		{"sqlite", `SELECT a AS [a'] FROM t WHERE a = "hush"`, "SELECT a AS ?"},
		{"sqlite", `SELECT $a('), "hush"`, "SELECT ?"},
		{"sqlite", "SELECT [a b 1], [c[d] FROM t", "SELECT [a b ?], [c[d] FROM t"},
		{"sqlite", "SELECT [a FROM t WHERE b = 'hush'", "SELECT ?"},
		// Postgres reads [ as an array.
		{"postgres", "SELECT ARRAY['a]', 'hush'], b[1] FROM t", "SELECT ARRAY[?, ?], b[?] FROM t"},
		{"postgres", "SELECT ARRAY[E'a\\'] hush', 'b']", "SELECT ARRAY[E?, ?]"},
		// SQLite reads ` ` as a name; Postgres has no such quote,
		// so the rest is hidden in doubt.
		{"sqlite", "SELECT `a'` FROM t WHERE b = 'hush'", "SELECT `a'` FROM t WHERE b = ?"},
		{"postgres", "SELECT ` 'hush' `, b", "SELECT ?"},
		{"postgres", "SELECT a FROM t WHERE `a'` = 'hush'", "SELECT a FROM t WHERE ?"},
		{"postgres", "SELECT `a b` FROM t WHERE `a` = 'hush'", "SELECT `a b` FROM t WHERE `a` = ?"},
		// A quote that is never closed.
		{"sqlite", "SELECT `a FROM t WHERE b = 'hush'", "SELECT ?"},
		{"sqlite", `SELECT "a FROM t WHERE b = 'hush'`, "SELECT ?"},
		{"postgres", `SELECT "a FROM t WHERE b = 'hush'`, "SELECT ?"},
		{"postgres", "SELECT 'a'' FROM t WHERE b = hush", "SELECT ?"},
		// Double quotes hold a name.
		{"postgres", `SELECT "a'", "it's b" FROM t WHERE c = 'hush'`, `SELECT "a'", "it's b" FROM t WHERE c = ?`},
		{"sqlite", `SELECT "t"."first name" FROM t`, `SELECT "t"."first name" FROM t`},
		{"sqlite", `SELECT "a-b", "a.b", "it's" FROM t WHERE c = 'hush'`, `SELECT "a-b", "a.b", "it's" FROM t WHERE c = ?`},
		// A backslash escapes in E'...' of Postgres alone, and in the
		// strings on the next lines that go on with one.
		{"postgres", "SELECT E'a\\' hush'", "SELECT E?"},
		{"postgres", "SELECT E'a'\n'b\\' hush'", "SELECT E? ?"},
		{"postgres", "SELECT E'a'\n'\\'hush', E'a'\n\f'\\'hush'", "SELECT E? ?"},
		{"postgres", "SELECT E'a'\v\n\f'\\'hush'", "SELECT E? ?"},
		{"postgres", "SELECT a AS `a'` FROM t WHERE a = 'hush'", "SELECT a AS ?"},
		{"postgres", "SELECT a LIKE'b\\', 'hush'", "SELECT a LIKE?"},
		{"sqlite", "SELECT E'a\\', 'hush'", "SELECT E?"},
		{"sqlite", "SELECT E'a', 1", "SELECT E?, ?"},
		// $a$ opens a string in Postgres and is a variable in SQLite, where
		// the rest is hidden in doubt.
		{"postgres", "SELECT $é$ hush $é$, 1", "SELECT ?"},
		{"postgres", "SELECT é$a$, ' $a$ hush'", "SELECT é?"},
		{"postgres", "SELECT $1$a$ hush $a$", "SELECT ?"},
		{"postgres", "SELECT 1$a$ hush $a$", "SELECT ?"},
		{"sqlite", "SELECT $a$, ' $a$ hush'", "SELECT ?"},
		{"sqlite", "SELECT $a$ hush $a$", "SELECT ?"},
		{"sqlite", "SELECT $a('), 'hush'", "SELECT ?"},
		{"sqlite", "SELECT $a(' hush'", "SELECT ?"},
		// A comment nests in Postgres alone, where a \r ends a line too.
		{"sqlite", "SELECT /* /* */ ' */ hush'", "SELECT ?"},
		{"sqlite", "SELECT 1 /* /*/ ' */ hush'", "SELECT ? ?"},
		{"sqlite", "SELECT é$a('), hush')", "SELECT é$a(?)"},
		{"postgres", "SELECT é1$a$, ' $a$ hush'", "SELECT é?"},
		{"postgres", "SELECT /* /* */ ' hush */ 1", "SELECT ?"},
		{"postgres", "SELECT 1 -- a\r, 'b\n hush'", "SELECT ? ?"},
	} {
		if got := Clean(c.in, c.engine).Text; got != c.want {
			t.Errorf("%s: Clean(%q) = %q, want %q", c.engine, c.in, got, c.want)
		}
	}
}

// TestCleanRandom checks that no value shows in statements put together from
// the pieces an engine reads as one name, value, comment or sign.
func TestCleanRandom(t *testing.T) {
	both := []string{"'hush'", "'hush '' \" ` [ -- /* '", "'] hush'", "' */ hush'", "'$a$ hush'", "'\nhush'", ", 'hush\\'", `"a"`, `"b c"`, "SELECT", "a", "LIKE", "E", "1.5", "=", ",", "(", ")", "-- it's\n", "/* it's \" [ ` */", "$1", ".", "é", "*"}
	own := map[string][]string{
		"sqlite":   {"[a']", "[a\"]", "[a`]", "[a--]", "[a/*]", "[a$b$]", "[a b]", "[a[b]", "`a'`", "`a\"`", "`[`", "$a$", "$a(')", ":a", "@b", "/* /* */", "/* /*/"},
		"postgres": {"E'hush\\''", "e'\\\\\\' hush'", "$a$ hush ' $$ \" $a$", "$$ hush ' $a$ $$", "$é$ hush ' $é$", `"a'"`, `"b""["`, `"c--"`, "[", "]", "`", "/* /* ' */ \" */", "::", "é$a$"},
	}
	r := rand.New(rand.NewPCG(1, 2))
	for engine, pieces := range own {
		pieces = append(pieces, both...)
		for range 20000 {
			var b strings.Builder
			for range 1 + r.IntN(8) {
				b.WriteString(pieces[r.IntN(len(pieces))] + " ")
			}

			if got := Clean(b.String(), engine).Text; strings.Contains(got, "hush") {
				t.Fatalf("%s: Clean(%q) = %q", engine, b.String(), got)
			}
		}
	}
}

// TestWrites checks which statements may write, on one engine or the other.
func TestWrites(t *testing.T) {
	for q, want := range map[string]bool{
		"SELECT * FROM t WHERE name = 'DROP'":                       false,
		"select id from t":                                          false,
		"WITH x AS (SELECT 1) SELECT * FROM x":                      false,
		"WITH x AS (DELETE FROM t RETURNING id) SELECT * FROM x":    true,
		"SELECT * FROM t FOR UPDATE":                                true,
		"SELECT id INTO archive FROM t":                             true,
		"INSERT INTO t VALUES (1)":                                  true,
		"PRAGMA foreign_keys = ON":                                  true,
		"EXPLAIN SELECT 1":                                          false,
		"SELECT nextval('orders_id_seq')":                           true,
		"SELECT 'é' AS name":                                        false,
		"SELECT 1 " + strings.Repeat("-- x\n", 1) + " /* UPDATE */": false,
		// SQLite ends a comment at its first */, so it runs this DELETE;
		// a nested comment counts as a write on any engine.
		"SELECT 1 /* /* */ ; DELETE FROM t; /* */": true,
		"SELECT 1 /* a */ /* b */":                 false,
		"":                                         true,
		// A name in double quotes is no command, but nextval can be quoted.
		`SELECT "refresh", t."lock" FROM t`: false,
		`SELECT "a""copy" FROM t`:           true,
		// SQLite reads [a"] as a name, and Postgres $é$ as a quote, so what
		// looks quoted here is a command there.
		`SELECT [a"] FROM t; DELETE FROM t; SELECT [b"] FROM t`: true,
		`SELECT $é$ " $é$; DELETE FROM t; SELECT $é$ " $é$`:     true,
		"WITH [a'] AS (SELECT 1) DELETE FROM t WHERE n = 'x'":   true,
		"SELECT [a`] FROM t; DELETE FROM t WHERE `a` = 1":       true,
		"SELECT [a--] FROM t; DELETE FROM t":                    true,
		"SELECT [a/*] FROM t; DELETE FROM t; SELECT 1 /* */":    true,
		"SELECT [$$] FROM t; DELETE FROM t; SELECT [$$] FROM t": true,
		`SELECT 1 INTO"t"FROM x`:                                true,
		`SELECT refresh FROM t`:                                 true,
		`SELECT "nextval"('orders_id_seq')`:                     true,
		`SELECT "a" FROM t; DELETE FROM t WHERE "a" = 1`:        true,
		"SELECT `a\"` FROM t; DELETE FROM t WHERE \"a\" = 1":    true,
		`SELECT "a FROM t; DELETE FROM t`:                       true,
	} {
		if got := Clean(q, "postgres").Writes || Clean(q, "sqlite").Writes; got != want {
			t.Errorf("Writes(%q) = %v, want %v", q, got, want)
		}
	}

	// The engine that runs the statement sees the write.
	for q, engine := range map[string]string{
		"SELECT $a$, 1; DELETE FROM t WHERE b = $a$":     "sqlite",
		"WITH é$a(x, y) AS (SELECT 1, 2) DELETE FROM t":  "sqlite",
		"SELECT 1 /* /*/; DELETE FROM t":                 "sqlite",
		"SELECT é1$a$, 1; DELETE FROM t WHERE b = é1$a$": "postgres",
		"SELECT 1 AS é$a$é1$a$; DELETE FROM t":           "postgres",
		"SELECT ARRAY['x']é1$a$; DELETE FROM t":          "postgres",
	} {
		if !Clean(q, engine).Writes {
			t.Errorf("Writes(%q) = false on %s", q, engine)
		}
	}

	// Postgres reads [ as an array, and a word in its strings is no command.
	for _, q := range []string{
		"SELECT ARRAY['it''s', 'DROP'], tags[1] FROM t",
		"SELECT ARRAY[E'a\\'] DROP', 'b'] FROM t",
		`SELECT a["copy"], b[(SELECT 1 /* x */)] FROM t`,
	} {
		if Clean(q, "postgres").Writes {
			t.Errorf("Writes(%q) = true on Postgres", q)
		}
	}

	// A word past the cut still counts.
	if !Clean("SELECT "+strings.Repeat("a, ", maxLen)+"b FOR UPDATE", "postgres").Writes {
		t.Fatal("FOR UPDATE past maxLen not seen")
	}
}
