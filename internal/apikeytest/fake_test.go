package apikeytest

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/db"
)

// scheme is the URL scheme of the fake databases.
const scheme = "apikeytest-fake"

// keyColumns are the columns apikey selects for a key.
var keyColumns = []string{"id", "user_id", "name", "hash", "kind", "actor", "scopes", "created_at", "last_used_at", "expires_at"}

// keySelect is apikey's select of a key's columns.
const keySelect = "SELECT id, user_id, name, hash, kind, actor, scopes, created_at, last_used_at, expires_at FROM api_keys"

// keyRow is one api_keys row.
type keyRow struct {
	id, user, name      string
	hash                []byte
	kind, actor, scopes string
	created             time.Time
	lastUsed, expires   *time.Time
}

// values returns the row in keyColumns order.
func (k *keyRow) values() []driver.Value {
	return []driver.Value{k.id, k.user, k.name, k.hash, k.kind, k.actor, k.scopes, k.created, timeValue(k.lastUsed), timeValue(k.expires)}
}

// timeValue returns *p, or nil for none.
func timeValue(p *time.Time) driver.Value {
	if p == nil {
		return nil
	}

	return *p
}

// ledgerRow is one migrations row.
type ledgerRow struct {
	name, hash string
	ranAt      time.Time
	ms         int64
}

// store is one fake database: a correct api_keys table on maps.
type store struct {
	mu sync.Mutex
	// table is "" for no api_keys table, "own" for apikey's, "app" for the
	// app's own.
	table  string
	keys   map[string]*keyRow
	ledger map[string]ledgerRow
}

// answer is what a statement gives back: rows for a query, n for an exec.
type answer struct {
	cols []string
	rows [][]driver.Value
	n    int64
	err  error
}

// call is one statement a store is asked, with its correct answer.
type call struct {
	sql  string
	args []driver.Value
	// next returns the answer a correct store gives, changing it.
	next func() answer
	// as answers another statement on the same store instead.
	as func(q string, args []driver.Value) answer
}

// wrongFunc answers a call wrongly; false leaves it to the store.
type wrongFunc func(c call) (answer, bool)

// stores holds the fake databases by URL.
var stores sync.Map

// wrong is the swap the running case makes, nil for none.
var wrong atomic.Pointer[wrongFunc]

// swap makes f answer the calls it takes until t ends.
func swap(t testing.TB, f wrongFunc) {
	t.Helper()

	wrong.Store(&f)
	t.Cleanup(func() { wrong.Store(nil) })
}

// fakeOpen names a new fake database for each call.
var fakeOpen Open = func(testing.TB) string {
	return fmt.Sprintf("%s://%d", scheme, seq.Add(1))
}

// seq numbers the fake databases.
var seq atomic.Int64

// fakeDriver opens the fake databases.
type fakeDriver struct{}

// init registers the fake driver.
func init() { db.Register(fakeDriver{}) }

// Schemes returns the fake scheme, and nope, so that TableClash's database
// it cannot open opens.
func (fakeDriver) Schemes() []string { return []string{scheme, "nope"} }

// Engine returns db.SQLite, so migrations take the sqlite files.
func (fakeDriver) Engine() db.Engine { return db.SQLite }

// Kind maps no error.
func (fakeDriver) Kind(error) error { return nil }

// Open returns a pool on the store url names, made on first use.
func (fakeDriver) Open(_ context.Context, url string) (*sql.DB, func() error, error) {
	st, _ := stores.LoadOrStore(url, &store{keys: map[string]*keyRow{}, ledger: map[string]ledgerRow{}})

	return sql.OpenDB(connector{st.(*store)}), nil, nil
}

// connector makes connections to one store.
type connector struct{ st *store }

// Connect returns a connection to the store.
func (c connector) Connect(context.Context) (driver.Conn, error) { return conn(c), nil }

// Driver returns no driver; the pool never asks.
func (connector) Driver() driver.Driver { return nil }

// conn is a connection to one store; a transaction on it commits nothing
// apart, as every statement applies at once.
type conn struct{ st *store }

// Prepare refuses; statements run through ExecContext and QueryContext.
func (conn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("fake: no prepare") }

// Close does nothing.
func (conn) Close() error { return nil }

// Begin starts a transaction.
func (c conn) Begin() (driver.Tx, error) { return c, nil }

// Commit does nothing.
func (conn) Commit() error { return nil }

// Rollback does nothing.
func (conn) Rollback() error { return nil }

// ExecContext runs q and returns its row count.
func (c conn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	a := c.st.ask(q, args)
	if a.err != nil {
		return nil, a.err
	}

	return driver.RowsAffected(a.n), nil
}

// QueryContext runs q and returns its rows.
func (c conn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	a := c.st.ask(q, args)
	if a.err != nil {
		return nil, a.err
	}

	return &rows{cols: a.cols, rows: a.rows}, nil
}

// rows are a query's answer.
type rows struct {
	cols []string
	rows [][]driver.Value
}

// Columns returns the column names.
func (r *rows) Columns() []string { return r.cols }

// Close does nothing.
func (r *rows) Close() error { return nil }

// Next copies the next row into dest.
func (r *rows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}

	copy(dest, r.rows[0])
	r.rows = r.rows[1:]

	return nil
}

// ask answers q on args, through the running swap when it takes the call.
func (st *store) ask(q string, named []driver.NamedValue) answer {
	args := make([]driver.Value, len(named))
	for i, v := range named {
		args[i] = v.Value
	}

	// Let the swap answer first; as locks the store itself.
	as := func(q string, args []driver.Value) answer {
		st.mu.Lock()
		defer st.mu.Unlock()

		return st.answer(q, args)
	}

	next := func() answer { return as(q, args) }
	if f := wrong.Load(); f != nil {
		if a, ok := (*f)(call{sql: q, args: args, next: next, as: as}); ok {
			return a
		}
	}

	return next()
}

// errNoTable is the error of a statement on a missing api_keys table.
var errNoTable = errors.New("fake: no such table: api_keys")

// answer is what a correct database answers to q on args. The caller holds
// mu.
func (st *store) answer(q string, args []driver.Value) answer {
	// The migrations ledger.
	switch {
	case strings.Contains(q, " AS tbl, "):
		// Without a row the ledger is made again, which changes nothing.
		a := answer{cols: []string{"tbl", "col"}}
		if len(st.ledger) > 0 {
			for _, col := range []string{"name", "hash", "ran_at", "ms"} {
				a.rows = append(a.rows, []driver.Value{"migrations", col})
			}
		}

		return a
	case strings.HasPrefix(q, "CREATE TABLE IF NOT EXISTS migrations"):
		return answer{}
	case strings.HasPrefix(q, "SELECT name, hash, ran_at, ms FROM migrations"):
		a := answer{cols: []string{"name", "hash", "ran_at", "ms"}}
		for _, name := range slices.Sorted(maps.Keys(st.ledger)) {
			r := st.ledger[name]
			if len(args) == 0 || args[0] == name {
				a.rows = append(a.rows, []driver.Value{r.name, r.hash, r.ranAt, r.ms})
			}
		}

		return a
	case strings.HasPrefix(q, "INSERT INTO migrations"):
		st.ledger[args[0].(string)] = ledgerRow{args[0].(string), args[1].(string), args[2].(time.Time), args[3].(int64)}

		return answer{n: 1}
	case strings.HasPrefix(q, "-- The API keys"):
		st.table = "own"

		return answer{}
	case strings.HasPrefix(q, "CREATE TABLE api_keys"):
		st.table = "app"

		return answer{}
	}

	// Every other statement needs the table.
	if st.table == "" {
		return answer{err: errNoTable}
	}

	return st.keyAnswer(q, args)
}

// keyAnswer is what a correct database answers to q on the api_keys table.
// The caller holds mu.
func (st *store) keyAnswer(q string, args []driver.Value) answer {
	// The column checks.
	switch q {
	case "SELECT 1 FROM api_keys WHERE 1 = 0":
		return answer{}
	case keySelect + " WHERE 1 = 0":
		if st.table != "own" {
			return answer{err: errors.New("fake: no such column: user_id")}
		}

		return answer{cols: keyColumns}
	}

	// The key statements.
	k := st.keys[str(args, 0)]
	switch q {
	case "INSERT INTO api_keys (id, user_id, name, hash, kind, actor, scopes, created_at, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)":
		st.keys[args[0].(string)] = &keyRow{
			id: args[0].(string), user: args[1].(string), name: args[2].(string), hash: args[3].([]byte),
			kind: args[4].(string), actor: args[5].(string), scopes: args[6].(string), created: args[7].(time.Time), expires: timeArg(args[8]),
		}

		return answer{n: 1}
	case keySelect + " WHERE id = $1":
		a := answer{cols: keyColumns}
		if k != nil {
			a.rows = [][]driver.Value{k.values()}
		}

		return a
	case keySelect + " WHERE user_id = $1 ORDER BY created_at DESC, id DESC":
		return st.list(args[0].(string))
	case "SELECT last_used_at FROM api_keys WHERE id = $1":
		a := answer{cols: []string{"last_used_at"}}
		if k != nil {
			a.rows = [][]driver.Value{{timeValue(k.lastUsed)}}
		}

		return a
	case "UPDATE api_keys SET last_used_at = $1 WHERE id = $2 AND (last_used_at IS NULL OR last_used_at < $3)":
		k = st.keys[str(args, 1)]
		if k == nil || k.lastUsed != nil && !k.lastUsed.Before(args[2].(time.Time)) {
			return answer{}
		}

		k.lastUsed = timeArg(args[0])

		return answer{n: 1}
	case "UPDATE api_keys SET last_used_at = NULL WHERE id = $1":
		if k == nil {
			return answer{}
		}

		k.lastUsed = nil

		return answer{n: 1}
	case "UPDATE api_keys SET last_used_at = $1 WHERE id = $2", "UPDATE api_keys SET expires_at = $1 WHERE id = $2":
		k = st.keys[str(args, 1)]
		if k == nil {
			return answer{}
		}

		if strings.Contains(q, "expires_at") {
			k.expires = timeArg(args[0])
		} else {
			k.lastUsed = timeArg(args[0])
		}

		return answer{n: 1}
	case "DELETE FROM api_keys WHERE id = $1 AND user_id = $2":
		if k == nil || k.user != args[1] {
			return answer{}
		}

		delete(st.keys, k.id)

		return answer{n: 1}
	case "DELETE FROM api_keys WHERE user_id = $1 RETURNING id":
		a := answer{cols: []string{"id"}}
		for _, r := range st.list(args[0].(string)).rows {
			delete(st.keys, r[0].(string))
			a.rows = append(a.rows, r[:1])
		}

		return a
	}

	return answer{err: fmt.Errorf("fake: unknown statement %q", q)}
}

// list returns user's keys, newest first. The caller holds mu.
func (st *store) list(user string) answer {
	var ks []*keyRow
	for _, k := range st.keys {
		if k.user == user {
			ks = append(ks, k)
		}
	}

	slices.SortFunc(ks, func(a, b *keyRow) int {
		return cmp.Or(b.created.Compare(a.created), strings.Compare(b.id, a.id))
	})

	a := answer{cols: keyColumns}
	for _, k := range ks {
		a.rows = append(a.rows, k.values())
	}

	return a
}

// str returns args[i] when it is a string, else "".
func str(args []driver.Value, i int) string {
	if i >= len(args) {
		return ""
	}

	s, _ := args[i].(string)

	return s
}

// timeArg returns a time argument as a pointer, nil for NULL.
func timeArg(v driver.Value) *time.Time {
	t, ok := v.(time.Time)
	if !ok {
		return nil
	}

	return &t
}
