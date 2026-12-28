// Package suitefaults_test checks that the db suite notices a database that
// gets a case wrong. It is a package of its own because it registers a
// driver, which the sqlite package's tests must not see.
package sqlite_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"modernc.org/sqlite"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/db/internal/dbtest"
	_ "go.vel.build/velocity/db/sqlite"
	"go.vel.build/velocity/internal/dbhook"
)

// settings are the sqlite driver's settings for a file.
const settings = "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate&_time_format=sqlite&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"

// uriEscape writes a path as a SQLite file: URI path, as the sqlite driver
// does, so the # of a subtest's folder stays part of the name.
var uriEscape = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

// kinds are the SQLite result codes the sqlite driver maps.
var kinds = map[int]error{
	1555: db.ErrUnique,
	2067: db.ErrUnique,
	787:  db.ErrForeignKey,
	1299: db.ErrNotNull,
	275:  db.ErrCheck,
}

// errFault is the error a rule injects.
var errFault = errors.New("injected fault")

// call is one step the database is asked to do.
type call struct {
	// N counts the calls since the rule was set, from 1.
	N int
	// Kind is exec, query, begin, commit or rollback.
	Kind string
	// Query is the SQL of an exec or a query, or the kind of a begin, a
	// commit or a rollback.
	Query string
}

// rule returns the SQL to run for c, or the error to fail it with.
type rule func(c call) (string, error)

// pass runs every call as it is.
func pass(c call) (string, error) { return c.Query, nil }

// failAt fails call n.
func failAt(n int) rule {
	return func(c call) (string, error) {
		if c.N == n {
			return "", errFault
		}

		return c.Query, nil
	}
}

// holds matches the calls whose kind and SQL, joined by a space, hold part.
func holds(part string) func(c call) bool {
	return func(c call) bool { return strings.Contains(c.Kind+" "+c.Query, part) }
}

// is matches the calls whose SQL is query.
func is(query string) func(c call) bool {
	return func(c call) bool { return c.Query == query }
}

// swap runs with in place of the nth call match takes, or of each one when
// nth is 0. For a commit or a rollback, with is the step taken instead.
func swap(match func(c call) bool, nth int, with string) rule {
	var seen atomic.Int64
	return func(c call) (string, error) {
		if !match(c) {
			return c.Query, nil
		}

		if n := seen.Add(1); nth != 0 && n != int64(nth) {
			return c.Query, nil
		}

		return with, nil
	}
}

// both applies a, then b to the calls a leaves as they are.
func both(a, b rule) rule {
	return func(c call) (string, error) {
		if q, err := a(c); err != nil || q != c.Query {
			return q, err
		}

		return b(c)
	}
}

// suiteFaults is the state of one faulty database: its engine and its rule.
type suiteFaults struct {
	engine db.Engine
	// flip makes every other Engine call after the first begin claim
	// Postgres, the first of them included.
	flip     bool
	flipping atomic.Bool
	flips    atomic.Int64
	rule     atomic.Pointer[rule]
	n        atomic.Int64
}

// do counts c and applies the rule to it.
func (f *suiteFaults) do(kind, query string) (string, error) {
	if kind == "begin" && f.flip {
		f.flipping.Store(true)
	}

	r := f.rule.Load()
	if r == nil {
		return query, nil
	}

	return (*r)(call{N: int(f.n.Add(1)), Kind: kind, Query: query})
}

// current is the faults the next database opens with.
var current atomic.Pointer[suiteFaults]

// faulty is a db.Driver of SQLite files whose steps a rule can change.
type faulty struct{}

// init registers the faulty driver.
func init() { db.Register(faulty{}) }

// Schemes returns faulty.
func (faulty) Schemes() []string { return []string{"faulty"} }

// Engine returns the engine the current faults claim.
func (faulty) Engine() db.Engine {
	f := current.Load()
	if f.flipping.Load() && f.flips.Add(1)%2 == 1 {
		return db.Postgres
	}

	return f.engine
}

// Open opens the file url names through the current faults.
func (faulty) Open(ctx context.Context, url string) (*sql.DB, func() error, error) {
	// Open the file as the sqlite driver does, behind the faults.
	path, _ := strings.CutPrefix(url, "faulty://")
	pool := sql.OpenDB(connector{dsn: "file:" + uriEscape.Replace(path) + "?" + settings, f: current.Load()})
	if err := pool.PingContext(ctx); err != nil {
		return nil, nil, errors.Join(err, pool.Close())
	}

	return pool, nil, nil
}

// Kind maps SQLite's constraint errors as the sqlite driver does.
func (faulty) Kind(err error) error {
	if se, ok := errors.AsType[*sqlite.Error](err); ok {
		return kinds[se.Code()]
	}

	return nil
}

// base is the SQLite driver the sqlite package registers its functions on.
var base = sync.OnceValue(func() driver.Driver {
	pool, _ := sql.Open("sqlite", "")
	defer pool.Close()

	return pool.Driver()
})

// connector opens SQLite connections behind f.
type connector struct {
	dsn string
	f   *suiteFaults
}

// Connect opens a connection.
func (c connector) Connect(context.Context) (driver.Conn, error) {
	base, err := base().Open(c.dsn)
	if err != nil {
		return nil, err
	}

	return &conn{base: base, f: c.f}, nil
}

// Driver returns the SQLite driver.
func (connector) Driver() driver.Driver { return base() }

// conn is a SQLite connection whose steps go through f.
type conn struct {
	base driver.Conn
	f    *suiteFaults
}

// Prepare prepares query on the base connection.
func (c *conn) Prepare(query string) (driver.Stmt, error) { return c.base.Prepare(query) }

// Close closes the base connection.
func (c *conn) Close() error { return c.base.Close() }

// Begin is not used: BeginTx is.
func (c *conn) Begin() (driver.Tx, error) { return nil, errors.New("use BeginTx") }

// BeginTx begins unless the rule fails it.
func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if _, err := c.f.do("begin", "begin"); err != nil {
		return nil, err
	}

	tx, err := c.base.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}

	return &txn{base: tx, f: c.f}, nil
}

// ExecContext runs the SQL the rule picks.
func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	q, err := c.f.do("exec", query)
	if err != nil {
		return nil, err
	}

	return c.base.(driver.ExecerContext).ExecContext(ctx, q, argsFor(q, query, args))
}

// QueryContext runs the SQL the rule picks.
func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, err := c.f.do("query", query)
	if err != nil {
		return nil, err
	}

	return c.base.(driver.QueryerContext).QueryContext(ctx, q, argsFor(q, query, args))
}

// argsFor drops args when the rule swapped query for SQL that takes none.
func argsFor(q, query string, args []driver.NamedValue) []driver.NamedValue {
	if q != query && !strings.Contains(q, "$") {
		return nil
	}

	return args
}

// txn is a SQLite transaction whose end goes through f.
type txn struct {
	base driver.Tx
	f    *suiteFaults
}

// Commit commits, or rolls back when the rule says so, failing when it
// gives an error.
func (t *txn) Commit() error {
	step, err := t.f.do("commit", "commit")
	if err != nil {
		return errors.Join(err, t.base.Rollback())
	}

	if step == "rollback" {
		return t.base.Rollback()
	}

	return t.base.Commit()
}

// Rollback rolls back, or commits when the rule says so, failing when it
// gives an error.
func (t *txn) Rollback() error {
	step, err := t.f.do("rollback", "rollback")
	if step == "commit" {
		return t.base.Commit()
	}

	return errors.Join(err, t.base.Rollback())
}

// suiteRecorder is a dbtest.T that keeps what the suite reports instead of
// failing, and ends the goroutine on a Fatal or a Skip as testing does.
type suiteRecorder struct {
	*testing.T
	log *msgs
}

// msgs are the messages of one run.
type msgs struct {
	mu   sync.Mutex
	list []string
}

// add keeps one message.
func (r suiteRecorder) add(msg string) {
	r.log.mu.Lock()
	defer r.log.mu.Unlock()

	r.log.list = append(r.log.list, msg)
}

// Helper does nothing.
func (r suiteRecorder) Helper() {}

// Error keeps the message.
func (r suiteRecorder) Error(args ...any) { r.add(fmt.Sprint(args...)) }

// Errorf keeps the message.
func (r suiteRecorder) Errorf(format string, args ...any) { r.add(fmt.Sprintf(format, args...)) }

// Fatal keeps the message and ends the goroutine.
func (r suiteRecorder) Fatal(args ...any) {
	r.add(fmt.Sprint(args...))
	r.T.SkipNow()
}

// Fatalf keeps the message and ends the goroutine.
func (r suiteRecorder) Fatalf(format string, args ...any) {
	r.add(fmt.Sprintf(format, args...))
	r.T.SkipNow()
}

// Skipf keeps the message and ends the goroutine.
func (r suiteRecorder) Skipf(format string, args ...any) {
	r.add("skip: " + fmt.Sprintf(format, args...))
	r.T.SkipNow()
}

// Run runs f as a subtest with a recorder that shares the messages.
func (r suiteRecorder) Run(name string, f func(t dbtest.T)) bool {
	return r.T.Run(name, func(t *testing.T) { f(suiteRecorder{T: t, log: r.log}) })
}

// check runs the suite's test name on a faulty database of engine with
// rule, and returns what the test reported and how many calls it made.
func check(t *testing.T, name string, engine db.Engine, r rule) ([]string, int) {
	t.Helper()

	return checkOn(t, name, &suiteFaults{engine: engine}, r)
}

// checkOn runs the suite's test name on a faulty database of f with rule,
// and returns what the test reported and how many calls it made.
func checkOn(t *testing.T, name string, f *suiteFaults, r rule) ([]string, int) {
	t.Helper()

	// Run the test on a new file, the rule set once the file is open.
	log := &msgs{}
	t.Run(name, func(t *testing.T) {
		dbtest.Tests()[name](suiteRecorder{T: t, log: log}, func(t dbtest.T, fn func(t dbtest.T, d *db.DB)) {
			t.Run("sqlite", func(t dbtest.T) {
				current.Store(f)
				cfg := db.DefaultConfig()
				cfg.URL = config.NewSecret("faulty://" + filepath.Join(t.TempDir(), "test.db"))
				d, err := dbhook.Open.(func(context.Context, db.Config) (*db.DB, error))(t.Context(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer d.Close()

				f.rule.Store(&r)
				fn(t, d)
			})
		})
	})

	return log.list, int(f.n.Load())
}

// expectFails are the tests whose every call fails on a sound database too,
// or that make no call, so a failed call goes unnoticed.
var expectFails = []string{"Engine", "ErrorValues", "MigrateDone", "QuerySQLError"}

// TestSuiteNotices checks, for each test of the suite, that it passes on a
// sound database and fails when any one call fails.
func TestSuiteNotices(t *testing.T) {
	tests := dbtest.Tests()
	for _, name := range slices.Sorted(maps.Keys(tests)) {
		// A sound database passes.
		got, n := check(t, name, db.SQLite, pass)
		if len(got) != 0 {
			t.Errorf("%s on a sound database: %q", name, got)
			continue
		}

		// Failing each call in turn, the test notices at least once.
		noticed := 0
		for k := range n {
			if got, _ := check(t, name, db.SQLite, failAt(k+1)); len(got) != 0 {
				noticed++
			}
		}

		if noticed == 0 && !slices.Contains(expectFails, name) {
			t.Errorf("%s noticed none of %d failed calls", name, n)
		}
	}
}

// ledgerRead is the SQL Migrate and Status read the whole ledger with.
const ledgerRead = `SELECT name, hash, ran_at, ms FROM migrations`

// ranRow returns SQL that reads one ledger row for name, of a file whose
// text is sql.
func ranRow(name, sql string) string {
	sum := sha256.Sum256([]byte(sql))

	return fmt.Sprintf(`SELECT '%s' AS name, '%s' AS hash, CURRENT_TIMESTAMP AS ran_at, 0 AS ms`, name, hex.EncodeToString(sum[:]))
}

// TestSuiteCatches checks that each test of the suite fails on a database
// that gets one of its cases wrong without an error.
func TestSuiteCatches(t *testing.T) {
	// The admin migration reads as ran, so Migrate skips it.
	adminRan := swap(is(ledgerRead), 0, ranRow("0003_admin.sql", string(dbtest.Migrations()["0003_admin.sql"].Data)))

	// The raced test's first file reads as ran, and the second as changed.
	raced := both(
		swap(is(ledgerRead), 0, ranRow("0001_a.sql", `INSERT INTO migrations (name, hash, ran_at, ms) VALUES ('0002_b.sql', 'other', CURRENT_TIMESTAMP, 0)`)),
		swap(holds("WHERE name = $1"), 0, `SELECT '0002_b.sql' AS name, 'other' AS hash, CURRENT_TIMESTAMP AS ran_at, 0 AS ms`),
	)

	cases := []struct {
		test   string
		engine db.Engine
		rule   rule
		want   string
	}{
		{"Migrate", db.SQLite, adminRan, "ran 0001_users.sql 0002_keys.sqlite.sql, want"},
		{"MigrateConcurrent", db.SQLite, adminRan, "want 4 files once"},
		{"MigrateConcurrent", db.SQLite, swap(holds("SELECT count(*) FROM migrations"), 0, "SELECT 5"), "ledger [5]"},
		{"MigrateFails", db.SQLite, swap(holds("SELECT count(*) FROM b"), 0, "SELECT 0"), "tables b and c"},
		{"MigrateBadLedger", db.SQLite, swap(holds("pragma_table_info"), 0, "SELECT 'migrations' AS tbl, column1 AS col FROM (VALUES ('name'), ('hash'), ('ran_at'), ('ms'))"), "want \"belongs to something else\""},
		{"MigrateOldLedger", db.SQLite, swap(holds("pragma_table_info"), 0, "SELECT '' AS tbl, '' AS col"), "Migrate: "},
		{"MigrateTwoLedgers", db.SQLite, swap(holds("NOT EXISTS (SELECT 1 FROM migrations)"), 0, "SELECT 1 WHERE false"), "want \"the table migrations is empty\""},
		{"MigrateTxStatement", db.SQLite, swap(holds("SELECT count(*) FROM a"), 0, "SELECT 0"), "0001_a.sql ran"},
		{"MigrateRaced", db.SQLite, raced, "ran []; want [0001_a.sql]"},
		{"MigrateRaced", db.SQLite, swap(holds("SELECT * FROM b"), 0, "SELECT 1"), "table b exists"},
		{"MigrateRacedSame", db.SQLite, swap(holds("VALUES ('0002_b.sql'"), 0, "SELEC"), "want [0001_a.sql], nil"},
		{"MigrateRacedSame", db.SQLite, swap(holds("SELECT * FROM b"), 0, "SELECT 1"), "table b exists"},
		{"FactoryInTestTx", db.SQLite, swap(holds("rollback"), 0, "commit"), "after the test: 5 rows; want 0"},
		{"QueryStruct", db.SQLite, swap(holds("ORDER BY id"), 0, "SELECT id, name, qty, ok, at, data FROM items ORDER BY id DESC"), "got [{ID:2"},
		{"QuerySubsetAnyOrder", db.SQLite, swap(holds("WHERE id = $1"), 0, "SELECT qty, name FROM items WHERE id = 2"), "got [{ID:0 Name:pear"},
		{"QueryNullable", db.SQLite, swap(holds("NULL AS name"), 0, "SELECT name, NULL AS qty, NULL AS ok, seen, NULL AS data FROM items WHERE id = 1"), "want all nil"},
		{"QueryNullable", db.SQLite, swap(is("SELECT name, qty, ok, seen, data FROM items WHERE id = 1"), 0, "SELECT name, qty, ok, seen, data FROM items WHERE id = 2"), "got {Name:"},
		{"QueryScanError", db.SQLite, swap(holds("SELECT name FROM items"), 0, "SELECT qty FROM items"), "text into int: no error"},
		{"QuerySQLError", db.SQLite, swap(holds("query SELEC 1"), 0, "SELECT 1"), "bad SQL: no error"},
		{"QuerySQLError", db.SQLite, swap(holds("exec SELEC 1"), 0, "SELECT 1"), "bad SQL: no error"},
		{"Tx", db.SQLite, swap(holds("rollback"), 2, "commit"), "panic: 4 rows, want 3"},
		{"Vector", db.SQLite, swap(holds("ORDER BY id"), 0, "SELECT id, emb, opt FROM docs ORDER BY id DESC"), "rows = [{ID:2"},
		{"Vector", db.Postgres, swap(holds("CREATE EXTENSION"), 0, "SELECT 1"), "nearest = []"},
	}
	for _, c := range cases {
		if got, _ := check(t, c.test, c.engine, c.rule); !slices.ContainsFunc(got, func(m string) bool { return strings.Contains(m, c.want) }) {
			t.Errorf("%s: %q; want %q", c.test, got, c.want)
		}
	}
}

// TestSuiteEngine checks that the suite notices a driver whose engine
// changes between calls, and one that claims Postgres on SQLite, which also
// runs the suite's Postgres branches.
func TestSuiteEngine(t *testing.T) {
	// An engine that changes fails the transaction test.
	got, _ := checkOn(t, "Tx", &suiteFaults{engine: db.SQLite, flip: true}, pass)
	if !slices.ContainsFunc(got, func(m string) bool { return strings.HasPrefix(m, "tx engine postgres, want sqlite") }) {
		t.Errorf("flip: %q", got)
	}

	// Claiming Postgres, the engine test fails and the vector test skips.
	want := map[string]string{"Engine": "engine postgres, want sqlite", "Vector": "skip: pgvector is not installed"}
	for _, name := range slices.Sorted(maps.Keys(dbtest.Tests())) {
		got, _ := check(t, name, db.Postgres, pass)
		if w, ok := want[name]; ok && !slices.ContainsFunc(got, func(m string) bool { return strings.HasPrefix(m, w) }) {
			t.Errorf("%s as postgres: %q; want %q", name, got, w)
		}
	}
}
