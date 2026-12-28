package oauthtest

import (
	"bytes"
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
)

// fakeScheme is the URL scheme of the fake database.
const fakeScheme = "oauthtest-fake"

// init registers the fake driver.
func init() { db.Register(fakeDriver{}) }

// fakeDriver opens in-memory stores that run the statements the suite and
// oauth send, as SQLite would.
type fakeDriver struct{}

// Schemes returns the fake scheme.
func (fakeDriver) Schemes() []string { return []string{fakeScheme} }

// Engine returns SQLite, whose migration files the store reads.
func (fakeDriver) Engine() db.Engine { return db.SQLite }

// Open returns a pool on the store url names.
func (fakeDriver) Open(_ context.Context, url string) (*sql.DB, func() error, error) {
	st, _ := stores.LoadOrStore(url, &store{tables: map[string]*table{}})

	return sql.OpenDB(fakeConnector{st.(*store)}), nil, nil
}

// Kind returns ErrUnique for a repeated key.
func (fakeDriver) Kind(err error) error {
	if errors.Is(err, errUnique) {
		return db.ErrUnique
	}

	return nil
}

// errUnique is the store's error for a repeated key.
var errUnique = errors.New("fake: UNIQUE constraint failed")

// stores are the stores by URL; storeN numbers new ones.
var (
	stores sync.Map
	storeN atomic.Int64
)

// openFake names a new, empty store.
func openFake(testing.TB) string {
	return fakeScheme + "://" + strconv.FormatInt(storeN.Add(1), 10)
}

// row is one row by column.
type row map[string]driver.Value

// table is a table's rows; app marks a table of the app's own columns.
type table struct {
	app  bool
	rows []row
}

// store is one database.
type store struct {
	mu     sync.Mutex
	tables map[string]*table
}

// snapshot returns a copy of the tables.
func (s *store) snapshot() map[string]*table {
	out := make(map[string]*table, len(s.tables))
	for name, t := range s.tables {
		c := &table{app: t.app, rows: make([]row, len(t.rows))}
		for i, r := range t.rows {
			c.rows[i] = maps.Clone(r)
		}

		out[name] = c
	}

	return out
}

// result is what a statement gives back.
type result struct {
	cols []string
	rows [][]driver.Value
	n    int64
}

// fault runs ahead of each statement, under its store's lock: a result
// or an error it returns stands for the statement's own.
type fault func(st *store, q string, args []driver.Value) (*result, error)

// faults is the fault in force, if any.
var faults atomic.Pointer[fault]

// setFault puts f in force until t ends.
func setFault(t testing.TB, f fault) {
	t.Helper()
	faults.Store(&f)
	t.Cleanup(func() { faults.Store(nil) })
}

// fakeConnector connects to one store.
type fakeConnector struct{ st *store }

// Connect returns a connection to the store.
func (c fakeConnector) Connect(context.Context) (driver.Conn, error) { return &fakeConn{st: c.st}, nil }

// Driver returns nil: the pool never asks for it.
func (fakeConnector) Driver() driver.Driver { return nil }

// fakeConn is one connection to a store.
type fakeConn struct{ st *store }

// Prepare is not supported; database/sql uses ExecContext and QueryContext.
func (*fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("fake: no prepare") }

// Close does nothing.
func (*fakeConn) Close() error { return nil }

// Begin begins a transaction.
func (c *fakeConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx begins a transaction that a rollback undoes.
func (c *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()

	return &fakeTx{st: c.st, saved: c.st.snapshot()}, nil
}

// ExecContext runs q.
func (c *fakeConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	res, err := c.st.run(ctx, q, args)
	if err != nil {
		return nil, err
	}

	return driver.RowsAffected(res.n), nil
}

// QueryContext runs q and returns its rows.
func (c *fakeConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	res, err := c.st.run(ctx, q, args)
	if err != nil {
		return nil, err
	}

	return &fakeRows{res: res}, nil
}

// fakeTx is a transaction; Rollback puts the tables back.
type fakeTx struct {
	st    *store
	saved map[string]*table
}

// Commit keeps the changes.
func (*fakeTx) Commit() error { return nil }

// Rollback restores the tables as they were at Begin.
func (t *fakeTx) Rollback() error {
	t.st.mu.Lock()
	defer t.st.mu.Unlock()

	t.st.tables = t.saved

	return nil
}

// fakeRows walks a result.
type fakeRows struct {
	res result
	i   int
}

// Columns returns the column names.
func (r *fakeRows) Columns() []string { return r.res.cols }

// Close does nothing.
func (*fakeRows) Close() error { return nil }

// Next copies the next row into dest.
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.i == len(r.res.rows) {
		return io.EOF
	}

	copy(dest, r.res.rows[r.i])
	r.i++

	return nil
}

// handler runs one statement on the tables it names.
type handler struct {
	tables []string
	// app lets the statement read a table of the app's own columns.
	app bool
	run func(s *store, a []driver.Value) (result, error)
}

// handlers are the statements the store knows, by their words.
var handlers = map[string]handler{}

// words returns q with its spaces collapsed.
func words(q string) string { return strings.Join(strings.Fields(q), " ") }

// on adds the statement q on tables.
func on(q string, tables []string, run func(s *store, a []driver.Value) (result, error)) {
	handlers[words(q)] = handler{tables: tables, run: run}
}

// createTable matches each table a migration file makes.
var createTable = regexp.MustCompile(`CREATE TABLE (oauth_\w+) \(`)

// run runs q with args on the store.
func (s *store) run(ctx context.Context, q string, named []driver.NamedValue) (result, error) {
	if err := ctx.Err(); err != nil {
		return result{}, err
	}

	args := make([]driver.Value, len(named))
	for i, v := range named {
		args[i] = v.Value
		if b, ok := v.Value.([]byte); ok && b == nil {
			args[i] = nil
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Let the fault answer it.
	if f := faults.Load(); f != nil {
		if res, err := (*f)(s, q, args); res != nil || err != nil {
			return *cmp.Or(res, &result{}), err
		}
	}

	return s.exec(q, args)
}

// exec runs q with args, the lock held.
func (s *store) exec(q string, args []driver.Value) (result, error) {
	// Make the tables a migration file or the suite names.
	w := words(q)
	if strings.HasPrefix(w, "CREATE TABLE oauth_") && strings.HasSuffix(w, "(id INTEGER PRIMARY KEY, label TEXT NOT NULL)") {
		s.tables[strings.Fields(w)[2]] = &table{app: true}
		return result{}, nil
	}

	if m := createTable.FindAllStringSubmatch(q, -1); strings.HasPrefix(q, "--") && m != nil {
		for _, name := range m {
			if _, ok := s.tables[name[1]]; ok {
				return result{}, fmt.Errorf("fake: table %s already exists", name[1])
			}

			s.tables[name[1]] = &table{}
		}

		return result{}, nil
	}

	// Run a known statement on tables that are there.
	h, ok := handlers[w]
	if !ok {
		return result{}, fmt.Errorf("fake: unknown statement %q", q)
	}

	for _, name := range h.tables {
		t, ok := s.tables[name]
		switch {
		case !ok:
			return result{}, fmt.Errorf("fake: no such table: %s", name)
		case t.app && !h.app:
			return result{}, fmt.Errorf("fake: no such column in %s", name)
		}
	}

	return h.run(s, args)
}

// now is the time a column's default takes.
func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// before reports whether a and b are both times and a is before b.
func before(a, b driver.Value) bool {
	at, aok := a.(time.Time)
	bt, bok := b.(time.Time)

	return aok && bok && at.Before(bt)
}

// same reports whether a and b are the same non-NULL value.
func same(a, b driver.Value) bool {
	switch av := a.(type) {
	case nil:
		return false
	case []byte:
		bv, ok := b.([]byte)
		return ok && bytes.Equal(av, bv)
	case time.Time:
		bv, ok := b.(time.Time)
		return ok && av.Equal(bv)
	}

	return a == b
}

// pick returns the columns cols of the rows of t that keep keeps.
func pick(t *table, cols []string, keep func(r row) bool) result {
	res := result{cols: cols, rows: [][]driver.Value{}}
	for _, r := range t.rows {
		if keep(r) {
			v := make([]driver.Value, len(cols))
			for i, c := range cols {
				v[i] = r[c]
			}

			res.rows = append(res.rows, v)
		}
	}

	return res
}

// remove deletes the rows of t that drop picks and returns them.
func remove(t *table, drop func(r row) bool) []row {
	var gone []row
	t.rows = slices.DeleteFunc(t.rows, func(r row) bool {
		if drop(r) {
			gone = append(gone, r)
			return true
		}

		return false
	})

	return gone
}

// change runs set on each row of t that keep keeps and returns how many.
func change(t *table, keep func(r row) bool, set func(r row)) result {
	var n int64
	for _, r := range t.rows {
		if keep(r) {
			set(r)
			n++
		}
	}

	return result{n: n}
}

// insert adds r to t unless a row has the same key columns.
func insert(t *table, key []string, defaults, r row) error {
	for _, old := range t.rows {
		if !slices.ContainsFunc(key, func(k string) bool { return !same(old[k], r[k]) }) {
			return errUnique
		}
	}

	full := maps.Clone(defaults)
	maps.Copy(full, r)
	t.rows = append(t.rows, full)

	return nil
}

// The column lists the statements read.
var (
	clientRead = []string{"id", "name", "uri", "logo", "redirect_uris", "secret_hash", "origin"}
	grantRead  = []string{"id", "user_id", "client_id", "client_name", "resource", "scopes", "code_hash", "code_expires_at", "code_challenge", "redirect_uri", "refresh_hash", "refresh_prev_hash", "refresh_replaced_at", "refresh_expires_at", "created_at", "used_at"}
	tokenRead  = []string{"owner", "resource", "issuer", "client_id", "scopes", "access", "refresh", "expires_at", "lease_until", "updated_at"}
)

// grantCols is oauth's list of the grant columns.
const grantCols = `id, user_id, client_id, client_name, resource, scopes, code_hash, code_expires_at, code_challenge, redirect_uri, refresh_hash, refresh_prev_hash, refresh_replaced_at, refresh_expires_at, created_at, used_at`

// clientDefaults, grantDefaults, tokenDefaults and registrationDefaults
// are each table's column defaults.
func clientDefaults() row { return row{"uri": "", "logo": "", "created_at": now()} }

func grantDefaults() row {
	return row{"client_name": "", "created_at": now(), "used_at": now()}
}

func tokenDefaults() row { return row{"created_at": now(), "updated_at": now()} }

func registrationDefaults() row { return row{"created_at": now()} }

// grantOf returns a grant row for a client with the suite's values.
func grantOf(id, user, client string, resource, redirect driver.Value) row {
	return row{"id": id, "user_id": user, "client_id": client, "resource": resource, "scopes": "[]", "redirect_uri": redirect}
}

// hasGrant reports whether the grants hold one of client.
func (s *store) hasGrant(client driver.Value) bool {
	return slices.ContainsFunc(s.tables["oauth_grants"].rows, func(g row) bool { return same(g["client_id"], client) })
}

// none is a statement's empty result.
func none(*store, []driver.Value) (result, error) { return result{}, nil }

// init adds every statement.
func init() {
	clients, grants, tokens, regs, ledger := []string{"oauth_clients"}, []string{"oauth_grants"}, []string{"oauth_tokens"}, []string{"oauth_registrations"}, []string{"migrations"}
	both := []string{"oauth_clients", "oauth_grants"}

	// The ledger of db.Migrate.
	handlers[words(`CREATE TABLE IF NOT EXISTS migrations (
	name TEXT PRIMARY KEY,
	hash TEXT NOT NULL,
	ran_at TIMESTAMP NOT NULL,
	ms BIGINT NOT NULL
)`)] = handler{run: func(s *store, _ []driver.Value) (result, error) {
		if s.tables["migrations"] == nil {
			s.tables["migrations"] = &table{}
		}

		return result{}, nil
	}}
	ranCols := []string{"name", "hash", "ran_at", "ms"}
	for _, q := range []string{
		`SELECT 'migrations' AS tbl, name AS col FROM pragma_table_info('migrations', 'main')
UNION ALL SELECT 'velocity_migrations', name FROM pragma_table_info('velocity_migrations', 'main')`,
		`SELECT c.relname::text AS tbl, coalesce(a.attname::text, '') AS col
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE n.nspname = current_schema() AND c.relname IN ('migrations', 'velocity_migrations')`,
	} {
		handlers[words(q)] = handler{run: func(s *store, _ []driver.Value) (result, error) {
			r := result{cols: []string{"tbl", "col"}}
			if s.tables["migrations"] != nil {
				for _, col := range ranCols {
					r.rows = append(r.rows, []driver.Value{"migrations", col})
				}
			}

			return r, nil
		}}
	}

	on(`SELECT name, hash, ran_at, ms FROM migrations`, ledger, func(s *store, _ []driver.Value) (result, error) {
		return pick(s.tables["migrations"], ranCols, func(row) bool { return true }), nil
	})
	on(`SELECT name, hash, ran_at, ms FROM migrations WHERE name = $1`, ledger, func(s *store, a []driver.Value) (result, error) {
		return pick(s.tables["migrations"], ranCols, func(r row) bool { return same(r["name"], a[0]) }), nil
	})
	on(`INSERT INTO migrations (name, hash, ran_at, ms) VALUES ($1, $2, $3, $4)`, ledger, func(s *store, a []driver.Value) (result, error) {
		return result{n: 1}, insert(s.tables["migrations"], []string{"name"}, row{}, row{"name": a[0], "hash": a[1], "ran_at": a[2], "ms": a[3]})
	})

	// The table checks: a table of the app's own passes SELECT 1, not the
	// columns.
	for _, name := range []string{"oauth_clients", "oauth_grants", "oauth_tokens", "oauth_registrations"} {
		handlers[words(`SELECT 1 FROM `+name+` WHERE 1 = 0`)] = handler{tables: []string{name}, app: true, run: none}
	}

	on(`SELECT id, name, uri, logo, redirect_uris, secret_hash, origin, created_at FROM oauth_clients WHERE 1 = 0`, clients, none)
	on(`SELECT id, user_id, client_id, client_name, resource, scopes, code_hash, code_expires_at, code_challenge, redirect_uri, refresh_hash, refresh_prev_hash, refresh_replaced_at, refresh_expires_at, created_at, used_at FROM oauth_grants WHERE 1 = 0`, grants, none)
	on(`SELECT owner, resource, issuer, client_id, scopes, access, "refresh", expires_at, lease_until, created_at, updated_at FROM oauth_tokens WHERE 1 = 0`, tokens, none)
	on(`SELECT issuer, client_id, secret, created_at FROM oauth_registrations WHERE 1 = 0`, regs, none)

	issuerStatements(clients, grants, both)
	connectorStatements(tokens, regs)
	suiteStatements(clients, grants, both, tokens, regs)
}

// issuerStatements adds the Issuer's statements.
func issuerStatements(clients, grants, both []string) {
	all := func(row) bool { return true }
	on(`SELECT id, name, uri, logo, redirect_uris, secret_hash, origin FROM oauth_clients WHERE id = $1`, clients, func(s *store, a []driver.Value) (result, error) {
		return pick(s.tables["oauth_clients"], clientRead, func(r row) bool { return same(r["id"], a[0]) }), nil
	})
	on(`DELETE FROM oauth_clients WHERE id = $1 AND origin = 'removed'`, clients, func(s *store, a []driver.Value) (result, error) {
		return result{n: int64(len(remove(s.tables["oauth_clients"], func(r row) bool { return same(r["id"], a[0]) && r["origin"] == "removed" })))}, nil
	})
	on(`INSERT INTO oauth_clients (id, name, redirect_uris, secret_hash, origin, created_at) VALUES ($1, $2, $3, $4, $5, $6)`, clients, func(s *store, a []driver.Value) (result, error) {
		return result{n: 1}, insert(s.tables["oauth_clients"], []string{"id"}, clientDefaults(), row{"id": a[0], "name": a[1], "redirect_uris": a[2], "secret_hash": a[3], "origin": a[4], "created_at": a[5]})
	})
	on(`DELETE FROM oauth_grants WHERE client_id = $1 RETURNING id, user_id`, grants, func(s *store, a []driver.Value) (result, error) {
		gone := remove(s.tables["oauth_grants"], func(r row) bool { return same(r["client_id"], a[0]) })
		return pick(&table{rows: gone}, []string{"id", "user_id"}, all), nil
	})
	on(`DELETE FROM oauth_clients WHERE id = $1`, clients, func(s *store, a []driver.Value) (result, error) {
		return result{n: int64(len(remove(s.tables["oauth_clients"], func(r row) bool { return same(r["id"], a[0]) })))}, nil
	})
	on(`INSERT INTO oauth_clients (id, name, redirect_uris, origin, created_at) VALUES ($1, '', '[]', 'removed', $2)`, clients, func(s *store, a []driver.Value) (result, error) {
		return result{n: 1}, insert(s.tables["oauth_clients"], []string{"id"}, clientDefaults(), row{"id": a[0], "name": "", "redirect_uris": "[]", "origin": "removed", "created_at": a[1]})
	})
	on(`INSERT INTO oauth_grants (id, user_id, client_id, client_name, resource, scopes, code_hash, code_expires_at, code_challenge, redirect_uri, created_at, used_at)
SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11 WHERE NOT EXISTS (SELECT 1 FROM oauth_clients WHERE id = $3 AND origin = 'removed') AND ($12 OR EXISTS (SELECT 1 FROM oauth_clients WHERE id = $3))`, both, func(s *store, a []driver.Value) (result, error) {
		cs := s.tables["oauth_clients"].rows
		removed := slices.ContainsFunc(cs, func(r row) bool { return same(r["id"], a[2]) && r["origin"] == "removed" })
		there := slices.ContainsFunc(cs, func(r row) bool { return same(r["id"], a[2]) })
		if removed || !(a[11] == true || there) {
			return result{}, nil
		}

		return result{n: 1}, insert(s.tables["oauth_grants"], []string{"id"}, grantDefaults(), row{"id": a[0], "user_id": a[1], "client_id": a[2], "client_name": a[3], "resource": a[4], "scopes": a[5], "code_hash": a[6], "code_expires_at": a[7], "code_challenge": a[8], "redirect_uri": a[9], "created_at": a[10], "used_at": a[10]})
	})
	on(`SELECT `+grantCols+` FROM oauth_grants WHERE user_id = $1 AND refresh_hash IS NOT NULL ORDER BY created_at DESC, id DESC`, grants, func(s *store, a []driver.Value) (result, error) {
		res := pick(s.tables["oauth_grants"], grantRead, func(r row) bool { return same(r["user_id"], a[0]) && r["refresh_hash"] != nil })
		slices.SortStableFunc(res.rows, func(x, y []driver.Value) int {
			return cmp.Or(y[14].(time.Time).Compare(x[14].(time.Time)), strings.Compare(y[0].(string), x[0].(string)))
		})

		return res, nil
	})
	on(`DELETE FROM oauth_grants WHERE id = $1 AND user_id = $2`, grants, func(s *store, a []driver.Value) (result, error) {
		return result{n: int64(len(remove(s.tables["oauth_grants"], func(r row) bool { return same(r["id"], a[0]) && same(r["user_id"], a[1]) })))}, nil
	})
	on(`DELETE FROM oauth_grants WHERE user_id = $1 RETURNING id`, grants, func(s *store, a []driver.Value) (result, error) {
		gone := remove(s.tables["oauth_grants"], func(r row) bool { return same(r["user_id"], a[0]) })
		return pick(&table{rows: gone}, []string{"id"}, all), nil
	})
	on(`SELECT id FROM oauth_grants WHERE id = $1 AND refresh_expires_at > $2`, grants, func(s *store, a []driver.Value) (result, error) {
		return pick(s.tables["oauth_grants"], []string{"id"}, func(r row) bool { return same(r["id"], a[0]) && before(a[1], r["refresh_expires_at"]) }), nil
	})
	on(`DELETE FROM oauth_grants WHERE id IN (SELECT id FROM oauth_grants WHERE (refresh_hash IS NULL AND code_expires_at < $1) OR refresh_expires_at < $1 LIMIT 100)`, grants, func(s *store, a []driver.Value) (result, error) {
		n := 0
		gone := remove(s.tables["oauth_grants"], func(r row) bool {
			if n < 100 && (r["refresh_hash"] == nil && before(r["code_expires_at"], a[0]) || before(r["refresh_expires_at"], a[0])) {
				n++
				return true
			}

			return false
		})

		return result{n: int64(len(gone))}, nil
	})
	on(`SELECT `+grantCols+` FROM oauth_grants WHERE code_hash = $1`, grants, func(s *store, a []driver.Value) (result, error) {
		return pick(s.tables["oauth_grants"], grantRead, func(r row) bool { return same(r["code_hash"], a[0]) }), nil
	})
	on(`UPDATE oauth_grants SET code_expires_at = NULL, refresh_hash = $2, refresh_expires_at = $3, used_at = $4 WHERE id = $1 AND code_expires_at IS NOT NULL`, grants, func(s *store, a []driver.Value) (result, error) {
		return change(s.tables["oauth_grants"], func(r row) bool { return same(r["id"], a[0]) && r["code_expires_at"] != nil }, func(r row) {
			r["code_expires_at"], r["refresh_hash"], r["refresh_expires_at"], r["used_at"] = nil, a[1], a[2], a[3]
		}), nil
	})
	on(`UPDATE oauth_grants SET refresh_prev_hash = refresh_hash, refresh_hash = $2, refresh_replaced_at = $3, refresh_expires_at = $4, used_at = $3 WHERE id = $1 AND refresh_hash = $5`, grants, func(s *store, a []driver.Value) (result, error) {
		return change(s.tables["oauth_grants"], func(r row) bool { return same(r["id"], a[0]) && same(r["refresh_hash"], a[4]) }, func(r row) {
			r["refresh_prev_hash"], r["refresh_hash"], r["refresh_replaced_at"], r["refresh_expires_at"], r["used_at"] = r["refresh_hash"], a[1], a[2], a[3], a[2]
		}), nil
	})
	on(`UPDATE oauth_grants SET refresh_prev_hash = NULL, refresh_hash = $2, refresh_replaced_at = $3, refresh_expires_at = $4, used_at = $3 WHERE id = $1 AND refresh_prev_hash = $5`, grants, func(s *store, a []driver.Value) (result, error) {
		return change(s.tables["oauth_grants"], func(r row) bool { return same(r["id"], a[0]) && same(r["refresh_prev_hash"], a[4]) }, func(r row) {
			r["refresh_prev_hash"], r["refresh_hash"], r["refresh_replaced_at"], r["refresh_expires_at"], r["used_at"] = nil, a[1], a[2], a[3], a[2]
		}), nil
	})
	on(`SELECT `+grantCols+` FROM oauth_grants WHERE id = $1`, grants, func(s *store, a []driver.Value) (result, error) {
		return pick(s.tables["oauth_grants"], grantRead, func(r row) bool { return same(r["id"], a[0]) }), nil
	})
	on(`DELETE FROM oauth_grants WHERE id = $1`, grants, func(s *store, a []driver.Value) (result, error) {
		return result{n: int64(len(remove(s.tables["oauth_grants"], func(r row) bool { return same(r["id"], a[0]) })))}, nil
	})

	// Registration's upkeep of the registered clients.
	unused := func(s *store, r row, at driver.Value) bool {
		return r["origin"] == "register" && before(r["created_at"], at) && !s.hasGrant(r["id"])
	}
	on(`DELETE FROM oauth_clients WHERE origin = 'register' AND created_at < $1 AND NOT EXISTS (SELECT 1 FROM oauth_grants WHERE oauth_grants.client_id = oauth_clients.id)`, both, func(s *store, a []driver.Value) (result, error) {
		return result{n: int64(len(remove(s.tables["oauth_clients"], func(r row) bool { return unused(s, r, a[0]) })))}, nil
	})
	on(`SELECT COUNT(*) FROM oauth_clients WHERE origin = 'register'`, clients, func(s *store, _ []driver.Value) (result, error) {
		n := len(pick(s.tables["oauth_clients"], nil, func(r row) bool { return r["origin"] == "register" }).rows)
		return result{cols: []string{"count"}, rows: [][]driver.Value{{int64(n)}}}, nil
	})
	on(`DELETE FROM oauth_clients WHERE id = (SELECT id FROM oauth_clients WHERE origin = 'register' AND created_at < $1 AND NOT EXISTS (SELECT 1 FROM oauth_grants WHERE oauth_grants.client_id = oauth_clients.id) ORDER BY created_at, id LIMIT 1)`, both, func(s *store, a []driver.Value) (result, error) {
		var oldest row
		for _, r := range s.tables["oauth_clients"].rows {
			if unused(s, r, a[0]) && (oldest == nil || before(r["created_at"], oldest["created_at"]) || same(r["created_at"], oldest["created_at"]) && r["id"].(string) < oldest["id"].(string)) {
				oldest = r
			}
		}

		if oldest == nil {
			return result{}, nil
		}

		return result{n: int64(len(remove(s.tables["oauth_clients"], func(r row) bool { return same(r["id"], oldest["id"]) })))}, nil
	})
}

// connectorStatements adds the Connector's statements.
func connectorStatements(tokens, regs []string) {
	on(`SELECT issuer FROM oauth_registrations WHERE client_id = $1`, regs, func(s *store, a []driver.Value) (result, error) {
		return pick(s.tables["oauth_registrations"], []string{"issuer"}, func(r row) bool { return same(r["client_id"], a[0]) }), nil
	})
	on(`SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1`, regs, func(s *store, a []driver.Value) (result, error) {
		return pick(s.tables["oauth_registrations"], []string{"client_id", "secret"}, func(r row) bool { return same(r["issuer"], a[0]) }), nil
	})
	keep := func(s *store, r row) (result, error) {
		if err := insert(s.tables["oauth_registrations"], []string{"issuer"}, registrationDefaults(), r); err != nil {
			return result{}, nil
		}

		return result{n: 1}, nil
	}
	on(`INSERT INTO oauth_registrations (issuer, client_id, created_at) VALUES ($1, $2, $3) ON CONFLICT (issuer) DO NOTHING`, regs, func(s *store, a []driver.Value) (result, error) {
		return keep(s, row{"issuer": a[0], "client_id": a[1], "created_at": a[2]})
	})
	on(`INSERT INTO oauth_registrations (issuer, client_id, secret, created_at) VALUES ($1, $2, $3, $4) ON CONFLICT (issuer) DO NOTHING`, regs, func(s *store, a []driver.Value) (result, error) {
		return keep(s, row{"issuer": a[0], "client_id": a[1], "secret": a[2], "created_at": a[3]})
	})
	on(`SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1 AND client_id = $2`, regs, func(s *store, a []driver.Value) (result, error) {
		return pick(s.tables["oauth_registrations"], []string{"client_id", "secret"}, func(r row) bool { return same(r["issuer"], a[0]) && same(r["client_id"], a[1]) }), nil
	})
	on(`SELECT COUNT(*) FROM oauth_tokens WHERE owner = $1 AND resource <> $2`, tokens, func(s *store, a []driver.Value) (result, error) {
		n := len(pick(s.tables["oauth_tokens"], nil, func(r row) bool { return same(r["owner"], a[0]) && !same(r["resource"], a[1]) }).rows)
		return result{cols: []string{"count"}, rows: [][]driver.Value{{int64(n)}}}, nil
	})
	on(`INSERT INTO oauth_tokens (owner, resource, issuer, client_id, scopes, access, refresh, expires_at, lease_until, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULL, $9, $9)
ON CONFLICT (owner, resource) DO UPDATE SET issuer = excluded.issuer, client_id = excluded.client_id, scopes = excluded.scopes, access = excluded.access, refresh = excluded.refresh, expires_at = excluded.expires_at, lease_until = NULL, updated_at = excluded.updated_at`, tokens, func(s *store, a []driver.Value) (result, error) {
		t := s.tables["oauth_tokens"]
		res := change(t, func(r row) bool { return same(r["owner"], a[0]) && same(r["resource"], a[1]) }, func(r row) {
			r["issuer"], r["client_id"], r["scopes"], r["access"], r["refresh"], r["expires_at"], r["lease_until"], r["updated_at"] = a[2], a[3], a[4], a[5], a[6], a[7], nil, a[8]
		})
		if res.n > 0 {
			return res, nil
		}

		return result{n: 1}, insert(t, []string{"owner", "resource"}, row{}, row{"owner": a[0], "resource": a[1], "issuer": a[2], "client_id": a[3], "scopes": a[4], "access": a[5], "refresh": a[6], "expires_at": a[7], "lease_until": nil, "created_at": a[8], "updated_at": a[8]})
	})
	on(`SELECT owner, resource, issuer, client_id, scopes, access, "refresh", expires_at, lease_until, updated_at FROM oauth_tokens WHERE owner = $1 AND resource = $2`, tokens, func(s *store, a []driver.Value) (result, error) {
		return pick(s.tables["oauth_tokens"], tokenRead, func(r row) bool { return same(r["owner"], a[0]) && same(r["resource"], a[1]) }), nil
	})
	on(`SELECT owner, resource, issuer, client_id, scopes, access, "refresh", expires_at, lease_until, updated_at FROM oauth_tokens WHERE owner = $1 ORDER BY resource`, tokens, func(s *store, a []driver.Value) (result, error) {
		res := pick(s.tables["oauth_tokens"], tokenRead, func(r row) bool { return same(r["owner"], a[0]) })
		slices.SortFunc(res.rows, func(x, y []driver.Value) int { return strings.Compare(x[1].(string), y[1].(string)) })

		return res, nil
	})
	on(`DELETE FROM oauth_tokens WHERE owner = $1 AND resource = $2`, tokens, func(s *store, a []driver.Value) (result, error) {
		return result{n: int64(len(remove(s.tables["oauth_tokens"], func(r row) bool { return same(r["owner"], a[0]) && same(r["resource"], a[1]) })))}, nil
	})

	// The Source's statements.
	mine := func(r row, a []driver.Value) bool { return same(r["owner"], a[0]) && same(r["resource"], a[1]) }
	on(`UPDATE oauth_tokens SET expires_at = $3 WHERE owner = $1 AND resource = $2`, tokens, func(s *store, a []driver.Value) (result, error) {
		return change(s.tables["oauth_tokens"], func(r row) bool { return mine(r, a) }, func(r row) { r["expires_at"] = a[2] }), nil
	})
	on(`UPDATE oauth_tokens SET lease_until = $3 WHERE owner = $1 AND resource = $2 AND (lease_until IS NULL OR lease_until < $4)`, tokens, func(s *store, a []driver.Value) (result, error) {
		return change(s.tables["oauth_tokens"], func(r row) bool { return mine(r, a) && (r["lease_until"] == nil || before(r["lease_until"], a[3])) }, func(r row) { r["lease_until"] = a[2] }), nil
	})
	on(`UPDATE oauth_tokens SET lease_until = NULL WHERE owner = $1 AND resource = $2 AND lease_until = $3`, tokens, func(s *store, a []driver.Value) (result, error) {
		return change(s.tables["oauth_tokens"], func(r row) bool { return mine(r, a) && same(r["lease_until"], a[2]) }, func(r row) { r["lease_until"] = nil }), nil
	})
	on(`UPDATE oauth_tokens SET scopes = $4, access = $5, refresh = $6, expires_at = $7, lease_until = NULL, updated_at = $8 WHERE owner = $1 AND resource = $2 AND lease_until = $3`, tokens, func(s *store, a []driver.Value) (result, error) {
		return change(s.tables["oauth_tokens"], func(r row) bool { return mine(r, a) && same(r["lease_until"], a[2]) }, func(r row) {
			r["scopes"], r["access"], r["refresh"], r["expires_at"], r["lease_until"], r["updated_at"] = a[3], a[4], a[5], a[6], nil, a[7]
		}), nil
	})
	on(`DELETE FROM oauth_tokens WHERE owner = $1 AND resource = $2 AND lease_until = $3`, tokens, func(s *store, a []driver.Value) (result, error) {
		return result{n: int64(len(remove(s.tables["oauth_tokens"], func(r row) bool { return mine(r, a) && same(r["lease_until"], a[2]) })))}, nil
	})
}

// suiteStatements adds the statements the suite itself runs.
func suiteStatements(clients, grants, both, tokens, regs []string) {
	all := func(row) bool { return true }
	setAll := func(q, name string, set func(r row, a []driver.Value)) {
		on(q, []string{name}, func(s *store, a []driver.Value) (result, error) {
			return change(s.tables[name], all, func(r row) { set(r, a) }), nil
		})
	}
	deleteAll := func(q, name string) {
		on(q, []string{name}, func(s *store, _ []driver.Value) (result, error) {
			return result{n: int64(len(remove(s.tables[name], all)))}, nil
		})
	}

	// The Issuer's tests.
	setAll(`UPDATE oauth_grants SET code_expires_at = $1`, "oauth_grants", func(r row, a []driver.Value) { r["code_expires_at"] = a[0] })
	setAll(`UPDATE oauth_grants SET refresh_replaced_at = $1`, "oauth_grants", func(r row, a []driver.Value) { r["refresh_replaced_at"] = a[0] })
	setAll(`UPDATE oauth_grants SET refresh_expires_at = $1`, "oauth_grants", func(r row, a []driver.Value) { r["refresh_expires_at"] = a[0] })
	setAll(`UPDATE oauth_grants SET code_expires_at = NULL`, "oauth_grants", func(r row, _ []driver.Value) { r["code_expires_at"] = nil })
	setAll(`UPDATE oauth_grants SET refresh_prev_hash = refresh_hash, refresh_hash = $1, refresh_replaced_at = $2`, "oauth_grants", func(r row, a []driver.Value) {
		r["refresh_prev_hash"], r["refresh_hash"], r["refresh_replaced_at"] = r["refresh_hash"], a[0], a[1]
	})
	deleteAll(`DELETE FROM oauth_grants`, "oauth_grants")
	on(`INSERT INTO oauth_grants (id, user_id, client_id, resource, scopes, code_expires_at, redirect_uri, refresh_hash, refresh_expires_at) VALUES ($1, 'u9', 'cli', $2, '[]', $3, $4, $5, $6)`, grants, func(s *store, a []driver.Value) (result, error) {
		g := grantOf(a[0].(string), "u9", "cli", a[1], a[3])
		g["code_expires_at"], g["refresh_hash"], g["refresh_expires_at"] = a[2], a[4], a[5]

		return result{n: 1}, insert(s.tables["oauth_grants"], []string{"id"}, grantDefaults(), g)
	})
	on(`SELECT id FROM oauth_grants WHERE user_id = 'u9' ORDER BY id`, grants, func(s *store, _ []driver.Value) (result, error) {
		res := pick(s.tables["oauth_grants"], []string{"id"}, func(r row) bool { return r["user_id"] == "u9" })
		slices.SortFunc(res.rows, func(x, y []driver.Value) int { return strings.Compare(x[0].(string), y[0].(string)) })

		return res, nil
	})
	on(`SELECT id FROM oauth_grants`, grants, func(s *store, _ []driver.Value) (result, error) {
		return pick(s.tables["oauth_grants"], []string{"id"}, all), nil
	})
	on(`SELECT origin FROM oauth_clients ORDER BY origin`, clients, func(s *store, _ []driver.Value) (result, error) {
		res := pick(s.tables["oauth_clients"], []string{"origin"}, all)
		slices.SortFunc(res.rows, func(x, y []driver.Value) int { return strings.Compare(x[0].(string), y[0].(string)) })

		return res, nil
	})
	on(`INSERT INTO oauth_grants (id, user_id, client_id, resource, scopes, code_hash, code_expires_at, redirect_uri) VALUES ('nochallenge', 'u2', 'cli', $1, '[]', $2, $3, $4)`, grants, func(s *store, a []driver.Value) (result, error) {
		g := grantOf("nochallenge", "u2", "cli", a[0], a[3])
		g["code_hash"], g["code_expires_at"] = a[1], a[2]

		return result{n: 1}, insert(s.tables["oauth_grants"], []string{"id"}, grantDefaults(), g)
	})
	on(`INSERT INTO oauth_clients (id, name, redirect_uris, origin, created_at) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000) SELECT 'r' || i, 'r', '[]', 'register', $1 FROM n`, clients, func(s *store, a []driver.Value) (result, error) {
		for i := range 1000 {
			if err := insert(s.tables["oauth_clients"], []string{"id"}, clientDefaults(), row{"id": "r" + strconv.Itoa(i+1), "name": "r", "redirect_uris": "[]", "origin": "register", "created_at": a[0]}); err != nil {
				return result{}, err
			}
		}

		return result{n: 1000}, nil
	})
	on(`UPDATE oauth_clients SET created_at = $1 WHERE id = 'r7'`, clients, func(s *store, a []driver.Value) (result, error) {
		return change(s.tables["oauth_clients"], func(r row) bool { return r["id"] == "r7" }, func(r row) { r["created_at"] = a[0] }), nil
	})
	on(`SELECT id FROM oauth_clients WHERE id = 'r7'`, clients, func(s *store, _ []driver.Value) (result, error) {
		return pick(s.tables["oauth_clients"], []string{"id"}, func(r row) bool { return r["id"] == "r7" }), nil
	})
	r1r2 := func(r row) bool { return r["id"] == "r1" || r["id"] == "r2" }
	on(`UPDATE oauth_clients SET created_at = $1 WHERE id IN ('r1', 'r2')`, clients, func(s *store, a []driver.Value) (result, error) {
		return change(s.tables["oauth_clients"], r1r2, func(r row) { r["created_at"] = a[0] }), nil
	})
	on(`SELECT id FROM oauth_clients WHERE id IN ('r1', 'r2')`, clients, func(s *store, _ []driver.Value) (result, error) {
		res := pick(s.tables["oauth_clients"], []string{"id"}, r1r2)
		slices.SortFunc(res.rows, func(x, y []driver.Value) int { return strings.Compare(x[0].(string), y[0].(string)) })

		return res, nil
	})
	grantEach := func(s *store, a []driver.Value, keep func(r row) bool) (result, error) {
		var n int64
		for _, c := range slices.Clone(s.tables["oauth_clients"].rows) {
			if c["origin"] == "register" && keep(c) {
				if err := insert(s.tables["oauth_grants"], []string{"id"}, grantDefaults(), grantOf("g-"+c["id"].(string), "u1", c["id"].(string), a[0], a[1])); err != nil {
					return result{}, err
				}

				n++
			}
		}

		return result{n: n}, nil
	}
	on(`INSERT INTO oauth_grants (id, user_id, client_id, resource, scopes, redirect_uri) SELECT 'g-' || id, 'u1', id, $1, '[]', $2 FROM oauth_clients WHERE origin = 'register' AND id <> 'r2'`, both, func(s *store, a []driver.Value) (result, error) {
		return grantEach(s, a, func(r row) bool { return r["id"] != "r2" })
	})
	on(`INSERT INTO oauth_grants (id, user_id, client_id, resource, scopes, redirect_uri) SELECT 'g-' || id, 'u1', id, $1, '[]', $2 FROM oauth_clients WHERE origin = 'register' AND NOT EXISTS (SELECT 1 FROM oauth_grants WHERE oauth_grants.client_id = oauth_clients.id)`, both, func(s *store, a []driver.Value) (result, error) {
		return grantEach(s, a, func(r row) bool { return !s.hasGrant(r["id"]) })
	})

	// The Connector's tests.
	setAll(`UPDATE oauth_tokens SET expires_at = $1, updated_at = $2`, "oauth_tokens", func(r row, a []driver.Value) { r["expires_at"], r["updated_at"] = a[0], a[1] })
	setAll(`UPDATE oauth_tokens SET expires_at = $1`, "oauth_tokens", func(r row, a []driver.Value) { r["expires_at"] = a[0] })
	setAll(`UPDATE oauth_tokens SET lease_until = $1`, "oauth_tokens", func(r row, a []driver.Value) { r["lease_until"] = a[0] })
	setAll(`UPDATE oauth_tokens SET lease_until = NULL`, "oauth_tokens", func(r row, _ []driver.Value) { r["lease_until"] = nil })
	deleteAll(`DELETE FROM oauth_tokens`, "oauth_tokens")
	deleteAll(`DELETE FROM oauth_registrations`, "oauth_registrations")
	on(`DELETE FROM oauth_tokens WHERE resource = 'https://api.fake/r'`, tokens, func(s *store, _ []driver.Value) (result, error) {
		return result{n: int64(len(remove(s.tables["oauth_tokens"], func(r row) bool { return r["resource"] == "https://api.fake/r" })))}, nil
	})
	reg := func(issuer string) func(s *store, a []driver.Value) (result, error) {
		return func(s *store, a []driver.Value) (result, error) {
			id, at := driver.Value("other"), a[0]
			if len(a) == 2 {
				id, at = a[0], a[1]
			}

			return result{n: 1}, insert(s.tables["oauth_registrations"], []string{"issuer"}, registrationDefaults(), row{"issuer": issuer, "client_id": id, "created_at": at})
		}
	}
	on(`INSERT INTO oauth_registrations (issuer, client_id, created_at) VALUES ('https://as.fake', 'other', $1)`, regs, reg("https://as.fake"))
	on(`INSERT INTO oauth_registrations (issuer, client_id, created_at) VALUES ('https://evil.fake', $1, $2)`, regs, reg("https://evil.fake"))
	on(`INSERT INTO oauth_registrations (issuer, client_id, created_at) VALUES ('https://other.test', $1, $2)`, regs, reg("https://other.test"))
	token := func(resource string, at driver.Value) row {
		return row{"owner": "u1", "resource": resource, "issuer": "i", "client_id": "c", "scopes": "[]", "access": "a", "expires_at": at}
	}
	on(`INSERT INTO oauth_tokens (owner, resource, issuer, client_id, scopes, access, expires_at) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 99) SELECT 'u1', 'https://x.test/' || i, 'i', 'c', '[]', 'a', $1 FROM n`, tokens, func(s *store, a []driver.Value) (result, error) {
		for i := range 99 {
			if err := insert(s.tables["oauth_tokens"], []string{"owner", "resource"}, tokenDefaults(), token("https://x.test/"+strconv.Itoa(i+1), a[0])); err != nil {
				return result{}, err
			}
		}

		return result{n: 99}, nil
	})
	on(`INSERT INTO oauth_tokens (owner, resource, issuer, client_id, scopes, access, expires_at) VALUES ('u1', 'https://x.test/100', 'i', 'c', '[]', 'a', $1)`, tokens, func(s *store, a []driver.Value) (result, error) {
		return result{n: 1}, insert(s.tables["oauth_tokens"], []string{"owner", "resource"}, tokenDefaults(), token("https://x.test/100", a[0]))
	})
}
