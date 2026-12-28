package mcptest

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/db"
	_ "go.vel.build/velocity/ratelimit/memory"
)

// The fake engine keeps each database in memory and runs the small part of
// SQL the suite and the code it tests send: CREATE TABLE, and SELECT,
// INSERT, UPDATE and DELETE on one table, with WHERE terms joined by AND.

// answer is what one statement returns.
type answer struct {
	cols []string
	rows [][]driver.Value
	n    int64
	err  error
}

// hook sees each statement before the engine runs it, the SQL with its
// spaces folded; next runs it as the engine would.
type hook func(q string, args []driver.Value, next func() answer) answer

// table is one table: its columns, the sets of columns that must be unique,
// and its rows.
type table struct {
	cols   []string
	unique [][]string
	rows   []map[string]driver.Value
}

// memDB is one database in memory.
type memDB struct {
	// write is SQLite's write lock: a transaction holds it from Begin.
	write sync.Mutex
	// mu guards tables.
	mu     sync.Mutex
	tables map[string]*table
	// hook, when set, sees each statement.
	hook hook
}

// fakeDriver opens the memory databases under scheme, as engine.
type fakeDriver struct {
	scheme string
	engine db.Engine
}

// The two fake drivers: one answers as SQLite, one as Postgres.
const (
	fakeScheme   = "mcptest-fake"
	fakePGScheme = "mcptest-fakepg"
)

// init registers both fake drivers.
func init() {
	db.Register(fakeDriver{fakeScheme, db.SQLite})
	db.Register(fakeDriver{fakePGScheme, db.Postgres})
}

// mems are the open memory databases, by URL.
var mems sync.Map

// memSeq numbers the memory databases.
var memSeq atomic.Int64

// newMem returns the URL of a new memory database under scheme, with h.
func newMem(scheme string, h hook) string {
	url := fmt.Sprintf("%s://db%d", scheme, memSeq.Add(1))
	mems.Store(url, &memDB{tables: map[string]*table{}, hook: h})

	return url
}

// Schemes returns the driver's scheme.
func (f fakeDriver) Schemes() []string { return []string{f.scheme} }

// Engine returns the engine the driver answers as.
func (f fakeDriver) Engine() db.Engine { return f.engine }

// Kind maps no error.
func (fakeDriver) Kind(error) error { return nil }

// Open opens the memory database url names.
func (fakeDriver) Open(_ context.Context, url string) (*sql.DB, func() error, error) {
	m, ok := mems.Load(url)
	if !ok {
		return nil, nil, fmt.Errorf("fake: no database %s", url)
	}

	return sql.OpenDB(fakeConn{m.(*memDB)}), nil, nil
}

// fakeConn is a connection to a memory database, and its connector.
type fakeConn struct{ m *memDB }

// fakeTx is a transaction on a memory database.
type fakeTx struct{ m *memDB }

func (c fakeConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (fakeConn) Driver() driver.Driver                          { return nil }
func (fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("fake: no prepared statements")
}
func (fakeConn) Close() error { return nil }

// Begin takes the write lock, as SQLite's BEGIN IMMEDIATE does; the hook
// sees it as the statement BEGIN.
func (c fakeConn) Begin() (driver.Tx, error) {
	if c.m.hook != nil {
		if a := c.m.hook("BEGIN", nil, func() answer { return answer{} }); a.err != nil {
			return nil, a.err
		}
	}

	c.m.write.Lock()

	return fakeTx(c), nil
}

// Commit lets the write lock go.
func (t fakeTx) Commit() error {
	t.m.write.Unlock()

	return nil
}

// Rollback lets the write lock go; the fake keeps what the statements did.
func (t fakeTx) Rollback() error {
	t.m.write.Unlock()

	return nil
}

// ExecContext runs q and returns the rows it changed.
func (c fakeConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	a := c.m.run(q, args)
	if a.err != nil {
		return nil, a.err
	}

	return driver.RowsAffected(a.n), nil
}

// QueryContext runs q and returns its rows.
func (c fakeConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	a := c.m.run(q, args)
	if a.err != nil {
		return nil, a.err
	}

	return &fakeRows{cols: a.cols, rows: a.rows}, nil
}

// fakeRows are a statement's rows.
type fakeRows struct {
	cols []string
	rows [][]driver.Value
}

func (r *fakeRows) Columns() []string { return r.cols }
func (*fakeRows) Close() error        { return nil }

// Next copies the next row into dest.
func (r *fakeRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}

	copy(dest, r.rows[0])
	r.rows = r.rows[1:]

	return nil
}

// spaces folds runs of white space.
var spaces = regexp.MustCompile(`\s+`)

// run passes q, its spaces folded, to the hook, then runs it.
func (m *memDB) run(raw string, named []driver.NamedValue) answer {
	q := strings.TrimSpace(spaces.ReplaceAllString(raw, " "))
	args := make([]driver.Value, len(named))
	for i, v := range named {
		args[i] = v.Value
	}

	next := func() answer {
		m.mu.Lock()
		defer m.mu.Unlock()

		return m.exec(raw, q, args)
	}

	if m.hook != nil {
		return m.hook(q, args, next)
	}

	return next()
}

// The statements the engine reads.
var (
	createRE  = regexp.MustCompile(`(?i)^CREATE TABLE (IF NOT EXISTS )?(\w+) \((.*)\)$`)
	selectRE  = regexp.MustCompile(`^SELECT (.+?) FROM (\w+)(?: WHERE (.+?))?(?: ORDER BY (.+?))?(?: LIMIT (\S+))?$`)
	insertRE  = regexp.MustCompile(`^INSERT INTO (\w+) \((.+?)\) VALUES \((.+?)\)(?: ON CONFLICT \((.+?)\) DO NOTHING)?$`)
	updateRE  = regexp.MustCompile(`^UPDATE (\w+) SET (.+?)(?: WHERE (.+))?$`)
	deleteRE  = regexp.MustCompile(`^DELETE FROM (\w+) WHERE (.+?)(?: RETURNING (\w+))?$`)
	subRE     = regexp.MustCompile(`^id IN \(SELECT id FROM (\w+) WHERE (.+) LIMIT \d+\)$`)
	commentRE = regexp.MustCompile(`--[^\n]*`)
	termRE    = regexp.MustCompile(`^(.+?) (=|<>|<=|<|>=|>) (.+)$`)
)

// exec runs q, raw as sent, on m, which the caller holds.
func (m *memDB) exec(raw, q string, args []driver.Value) answer {
	switch {
	case strings.HasPrefix(q, "SELECT pg_advisory"), strings.HasPrefix(q, "SET LOCAL"):
		return answer{cols: []string{"x"}, rows: [][]driver.Value{{int64(0)}}}
	case strings.Contains(q, " AS tbl, "):
		// The columns of the ledger, once it is there.
		a := answer{cols: []string{"tbl", "col"}}
		if _, ok := m.tables["migrations"]; ok {
			for _, col := range []string{"name", "hash", "ran_at", "ms"} {
				a.rows = append(a.rows, []driver.Value{"migrations", col})
			}
		}

		return a
	case strings.Contains(q, "CREATE "):
		return m.create(raw)
	case q == "SELECT 1":
		return answer{}
	case strings.HasPrefix(q, "SELECT "):
		return m.selectRows(q, args)
	case strings.HasPrefix(q, "INSERT "):
		return m.insert(q, args)
	case strings.HasPrefix(q, "UPDATE "):
		return m.update(q, args)
	case strings.HasPrefix(q, "DELETE "):
		return m.remove(q, args)
	}

	return answer{err: fmt.Errorf("fake: cannot run %q", q)}
}

// create runs the CREATE TABLE statements of a script; it skips indexes.
func (m *memDB) create(script string) answer {
	for st := range strings.SplitSeq(script, ";") {
		st = strings.TrimSpace(spaces.ReplaceAllString(commentRE.ReplaceAllString(st, ""), " "))
		if st == "" || strings.HasPrefix(st, "CREATE INDEX") {
			continue
		}

		g := createRE.FindStringSubmatch(st)
		if g == nil {
			return answer{err: fmt.Errorf("fake: cannot run %q", st)}
		}

		if _, ok := m.tables[g[2]]; ok {
			if g[1] != "" {
				continue
			}

			return answer{err: fmt.Errorf("fake: table %s already exists", g[2])}
		}

		m.tables[g[2]] = newTable(g[3])
	}

	return answer{}
}

// newTable reads a table's columns and keys from its definition.
func newTable(def string) *table {
	t := &table{}
	for _, part := range splitTop(def, ',') {
		part = strings.TrimSpace(part)
		word, rest, _ := strings.Cut(part, " ")
		switch strings.ToUpper(word) {
		case "PRIMARY":
			_, in, _ := strings.Cut(rest, "(")
			in, _, _ = strings.Cut(in, ")")
			t.unique = append(t.unique, names(in))

			continue
		case "UNIQUE", "CHECK", "FOREIGN", "CONSTRAINT":
			continue
		}

		t.cols = append(t.cols, word)
		up := strings.ToUpper(rest)
		if strings.Contains(up, "PRIMARY KEY") || strings.Contains(up, "UNIQUE") {
			t.unique = append(t.unique, []string{word})
		}
	}

	return t
}

// splitTop splits s at each sep outside parentheses.
func splitTop(s string, sep byte) []string {
	var out []string
	depth, from := 0, 0
	for i := range len(s) {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		case sep:
			if depth == 0 {
				out = append(out, s[from:i])
				from = i + 1
			}
		}
	}

	return append(out, s[from:])
}

// names splits a list of names.
func names(s string) []string {
	var out []string
	for n := range strings.SplitSeq(s, ",") {
		out = append(out, strings.TrimSpace(n))
	}

	return out
}

// tableOf returns table name, or an error answer.
func (m *memDB) tableOf(name string) (*table, *answer) {
	t, ok := m.tables[name]
	if !ok {
		return nil, &answer{err: fmt.Errorf("fake: no such table: %s", name)}
	}

	return t, nil
}

// has reports whether t has column c.
func (t *table) has(c string) bool { return slices.Contains(t.cols, c) }

// selectRows runs a SELECT.
func (m *memDB) selectRows(q string, args []driver.Value) answer {
	g := selectRE.FindStringSubmatch(q)
	if g == nil {
		return answer{err: fmt.Errorf("fake: cannot run %q", q)}
	}

	t, bad := m.tableOf(g[2])
	if bad != nil {
		return *bad
	}

	// Check the columns, then pick the rows.
	cols := names(g[1])
	for _, c := range cols {
		if c != "1" && !strings.EqualFold(c, "COUNT(*)") && !t.has(c) {
			return answer{err: fmt.Errorf("fake: no such column: %s", c)}
		}
	}

	rows, err := t.match(g[3], args)
	if err != nil {
		return answer{err: err}
	}

	// Order and cut them.
	if g[4] != "" {
		order(rows, g[4])
	}

	if g[5] != "" {
		n, err := operand(g[5], args)
		if err != nil {
			return answer{err: err}
		}

		rows = rows[:min(len(rows), int(n.(int64)))]
	}

	// COUNT(*) is one row.
	if strings.EqualFold(g[1], "COUNT(*)") {
		return answer{cols: []string{"count"}, rows: [][]driver.Value{{int64(len(rows))}}}
	}

	out := answer{cols: cols}
	for _, r := range rows {
		vals := make([]driver.Value, len(cols))
		for i, c := range cols {
			vals[i] = r[c]
			if c == "1" {
				vals[i] = int64(1)
			}
		}

		out.rows = append(out.rows, vals)
	}

	return out
}

// order sorts rows by a list of columns, each maybe DESC.
func order(rows []map[string]driver.Value, by string) {
	slices.SortStableFunc(rows, func(a, b map[string]driver.Value) int {
		for _, key := range names(by) {
			col, dir, _ := strings.Cut(key, " ")
			c, _ := compare(a[col], b[col])
			if dir == "DESC" {
				c = -c
			}

			if c != 0 {
				return c
			}
		}

		return 0
	})
}

// match returns the rows of t that where passes.
func (t *table) match(where string, args []driver.Value) ([]map[string]driver.Value, error) {
	var out []map[string]driver.Value
	for _, r := range t.rows {
		ok, err := holds(where, r, args)
		if err != nil {
			return nil, err
		}

		if ok {
			out = append(out, r)
		}
	}

	return out, nil
}

// holds reports whether row r passes where, terms joined by AND.
func holds(where string, r map[string]driver.Value, args []driver.Value) (bool, error) {
	if where == "" {
		return true, nil
	}

	for term := range strings.SplitSeq(where, " AND ") {
		ok, err := term1(term, r, args)
		if err != nil || !ok {
			return false, err
		}
	}

	return true, nil
}

// term1 reports whether r passes one term.
func term1(term string, r map[string]driver.Value, args []driver.Value) (bool, error) {
	// A parenthesised OR of terms.
	if inner, ok := strings.CutPrefix(term, "("); ok {
		for alt := range strings.SplitSeq(strings.TrimSuffix(inner, ")"), " OR ") {
			if ok, err := term1(alt, r, args); err != nil || ok {
				return ok, err
			}
		}

		return false, nil
	}

	if col, ok := strings.CutSuffix(term, " IS NULL"); ok {
		return r[col] == nil, nil
	}

	// col IN ('a', 'b').
	if col, list, ok := strings.Cut(term, " IN ("); ok {
		for _, lit := range names(strings.TrimSuffix(list, ")")) {
			v, err := operand(lit, args)
			if err != nil {
				return false, err
			}

			if c, ok := compare(r[col], v); ok && c == 0 {
				return true, nil
			}
		}

		return false, nil
	}

	// left op right.
	parts := termRE.FindStringSubmatch(term)
	if parts == nil {
		return false, fmt.Errorf("fake: cannot read term %q", term)
	}

	parts = parts[1:]

	left, err := value(parts[0], r, args)
	if err != nil {
		return false, err
	}

	right, err := value(parts[2], r, args)
	if err != nil {
		return false, err
	}

	c, ok := compare(left, right)
	if !ok {
		return false, nil
	}

	switch parts[1] {
	case "=":
		return c == 0, nil
	case "<>":
		return c != 0, nil
	case "<":
		return c < 0, nil
	case "<=":
		return c <= 0, nil
	case ">":
		return c > 0, nil
	case ">=":
		return c >= 0, nil
	}

	return false, fmt.Errorf("fake: cannot read term %q", term)
}

// value returns a column of r, COALESCE(col, 0), or an operand.
func value(s string, r map[string]driver.Value, args []driver.Value) (driver.Value, error) {
	if inner, ok := strings.CutPrefix(s, "COALESCE("); ok {
		col, _, _ := strings.Cut(inner, ",")
		if v := r[col]; v != nil {
			return v, nil
		}

		return int64(0), nil
	}

	if _, ok := r[s]; ok || isName(s) {
		return r[s], nil
	}

	return operand(s, args)
}

// isName reports whether s is a column name.
func isName(s string) bool {
	return s != "" && (s[0] == '_' || s[0] >= 'a' && s[0] <= 'z')
}

// operand returns $n, a quoted string or an integer.
func operand(s string, args []driver.Value) (driver.Value, error) {
	if n, ok := strings.CutPrefix(s, "$"); ok {
		i, err := strconv.Atoi(n)
		if err != nil || i < 1 || i > len(args) {
			return nil, fmt.Errorf("fake: no argument %s", s)
		}

		return args[i-1], nil
	}

	if lit, ok := strings.CutPrefix(s, "'"); ok {
		return strings.TrimSuffix(lit, "'"), nil
	}

	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("fake: cannot read %q", s)
	}

	return n, nil
}

// compare orders two values of one kind; NULL compares with nothing.
func compare(a, b driver.Value) (int, bool) {
	switch x := a.(type) {
	case int64:
		if y, ok := b.(int64); ok {
			return cmp.Compare(x, y), true
		}
	case string:
		if y, ok := b.(string); ok {
			return cmp.Compare(x, y), true
		}
	case bool:
		if y, ok := b.(bool); ok && x == y {
			return 0, true
		}

		return 1, b != nil
	case time.Time:
		if y, ok := b.(time.Time); ok {
			return x.Compare(y), true
		}
	}

	return 0, false
}

// insert runs an INSERT, doing nothing on a conflict it names.
func (m *memDB) insert(q string, args []driver.Value) answer {
	g := insertRE.FindStringSubmatch(q)
	if g == nil {
		return answer{err: fmt.Errorf("fake: cannot run %q", q)}
	}

	t, bad := m.tableOf(g[1])
	if bad != nil {
		return *bad
	}

	// Build the row.
	row := map[string]driver.Value{}
	cols, vals := names(g[2]), names(g[3])
	for i, c := range cols {
		if !t.has(c) {
			return answer{err: fmt.Errorf("fake: no such column: %s", c)}
		}

		v, err := operand(vals[i], args)
		if err != nil {
			return answer{err: err}
		}

		row[c] = v
	}

	// Check each unique set.
	for _, set := range t.unique {
		for _, r := range t.rows {
			if !same(r, row, set) {
				continue
			}

			if g[4] != "" && slices.Equal(names(g[4]), set) {
				return answer{}
			}

			return answer{err: fmt.Errorf("fake: UNIQUE constraint failed: %s.%s", g[1], strings.Join(set, ", "))}
		}
	}

	t.rows = append(t.rows, row)

	return answer{n: 1}
}

// same reports whether a and b agree on cols.
func same(a, b map[string]driver.Value, cols []string) bool {
	for _, c := range cols {
		if x, ok := compare(a[c], b[c]); !ok || x != 0 {
			return false
		}
	}

	return true
}

// update runs an UPDATE; a SET value may be col + 1.
func (m *memDB) update(q string, args []driver.Value) answer {
	g := updateRE.FindStringSubmatch(q)
	if g == nil {
		return answer{err: fmt.Errorf("fake: cannot run %q", q)}
	}

	t, bad := m.tableOf(g[1])
	if bad != nil {
		return *bad
	}

	rows, err := t.match(g[3], args)
	if err != nil {
		return answer{err: err}
	}

	// Work out every new value from the old row, then set them.
	for _, r := range rows {
		set := map[string]driver.Value{}
		for _, a := range names(g[2]) {
			col, expr, _ := strings.Cut(a, " = ")
			if base, ok := strings.CutSuffix(expr, " + 1"); ok {
				set[col] = r[base].(int64) + 1

				continue
			}

			v, err := operand(expr, args)
			if err != nil {
				return answer{err: err}
			}

			set[col] = v
		}

		maps.Copy(r, set)
	}

	return answer{n: int64(len(rows))}
}

// remove runs a DELETE, maybe of the ids a LIMIT subquery picks, maybe
// returning a column.
func (m *memDB) remove(q string, args []driver.Value) answer {
	g := deleteRE.FindStringSubmatch(q)
	if g == nil {
		return answer{err: fmt.Errorf("fake: cannot run %q", q)}
	}

	t, bad := m.tableOf(g[1])
	if bad != nil {
		return *bad
	}

	where := g[2]
	if s := subRE.FindStringSubmatch(where); s != nil {
		where = s[2]
	}

	// Keep the rows where fails.
	out := answer{cols: []string{g[3]}}
	var kept []map[string]driver.Value
	for _, r := range t.rows {
		ok, err := holds(where, r, args)
		if err != nil {
			return answer{err: err}
		}

		if !ok {
			kept = append(kept, r)

			continue
		}

		out.n++
		if g[3] != "" {
			out.rows = append(out.rows, []driver.Value{r[g[3]]})
		}
	}

	t.rows = kept

	return out
}

// fakeOpen returns an Open of new memory databases under scheme, each with
// h.
func fakeOpen(scheme string, h hook) Open {
	return func(testing.TB) string { return newMem(scheme, h) }
}

// TestFakeSuite runs the whole suite on both fake engines, which checks
// the fakes are stores the suite passes.
func TestFakeSuite(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { Run(t, fakeOpen(fakeScheme, nil)) })
	t.Run("postgres", func(t *testing.T) { Run(t, fakeOpen(fakePGScheme, nil)) })
}
