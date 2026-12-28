package sqltext

import (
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
		if got := Clean(in); (opText{got.Op, got.Text}) != want {
			t.Errorf("Clean(%q) = %+v, want %+v", in, got, want)
		}
	}

	// Long text is cut.
	long := Clean("SELECT " + strings.Repeat("a, ", maxLen))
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
		wg.Go(func() { c.Clean("SELECT 1") })
	}
	wg.Wait()

	if c.Clean("SELECT 1").Text != "SELECT ?" {
		t.Fatal("statement not cleaned")
	}

	c.n.Store(maxStatements)
	for range 10 {
		c.Clean("SELECT 2")
	}

	if _, ok := c.m.Load("SELECT 2"); ok {
		t.Fatal("cache grew past its cap")
	}

	// A full cache stops counting, so its count never wraps.
	if n := c.n.Load(); n != maxStatements {
		t.Fatalf("count = %d, want it to stay %d", n, maxStatements)
	}
}

// TestWrites checks which statements may write.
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
		// Postgres reads [ as an array; a ] and then such a word in one of
		// its strings counts as a write.
		"SELECT ARRAY['it''s', 'DROP'], tags[1] FROM t":      false,
		"SELECT ARRAY[E'a\\'] DROP', 'b'] FROM t":            true,
		`SELECT a["copy"], b[(SELECT 1 /* x */)] FROM t`:     false,
		`SELECT 1 INTO"t"FROM x`:                             true,
		`SELECT refresh FROM t`:                              true,
		`SELECT "nextval"('orders_id_seq')`:                  true,
		`SELECT "a" FROM t; DELETE FROM t WHERE "a" = 1`:     true,
		"SELECT `a\"` FROM t; DELETE FROM t WHERE \"a\" = 1": true,
		`SELECT "a FROM t; DELETE FROM t`:                    true,
	} {
		if got := Clean(q).Writes; got != want {
			t.Errorf("Writes(%q) = %v, want %v", q, got, want)
		}
	}

	// A word past the cut still counts.
	if !Clean("SELECT " + strings.Repeat("a, ", maxLen) + "b FOR UPDATE").Writes {
		t.Fatal("FOR UPDATE past maxLen not seen")
	}
}
