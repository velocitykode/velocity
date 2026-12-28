// Package db runs the app's own SQL on Postgres or SQLite and reads the rows
// into the app's structs.
//
// The app's database is app.DB, a core service: velocity.New builds it
// from the app's config struct, where a field named DB plus a Config field's
// name sets that setting, such as DBURL for URL or DBMaxOpenConns for
// MaxOpenConns, and a setting without a field keeps its default. It
// connects on its first query, so a command that never queries needs no
// database, and the app closes it after its OnClose funcs. app.DB is nil
// when DBURL is empty. The URL's scheme picks one of the drivers the
// program imports. Each driver is its own module, so an app links only the
// engines it uses:
//
//	import _ "go.vel.build/velocity/db/postgres"
//
//	type Config struct {
//		DBURL config.Secret `env:"DB_URL"`
//	}
//
//	d := app.DB
//
// Package go.vel.build/velocity/db/postgres opens postgres://user@host/name,
// and go.vel.build/velocity/db/sqlite opens sqlite://path or
// sqlite://:memory:. The SQL is the app's, written as constants with $1, $2
// placeholders on both engines:
//
//	type User struct {
//		ID    int64  `db:"id"`
//		Email string `db:"email"`
//	}
//
//	users, err := db.Query[User](ctx, d, `SELECT id, email FROM users WHERE id > $1`, 10)
//
// A column maps to the field whose db tag names it. Query refuses a column
// with no field and ignores a field with no tag. Times come back in UTC, cut
// to the microsecond on both engines, and a pointer field holds a NULL as nil.
//
// The SQL parameter takes constants: a string variable, or a constant joined
// with one, does not compile, so values from outside travel as arguments.
// This stops mistakes, not intent: generic code with a ~string type
// parameter, or reflect, can still pass text built at run time.
//
// A Vector is an embedding: it binds to a pgvector vector column on
// Postgres and to a BLOB on SQLite, whose driver adds pgvector's distance
// functions, and scans back from either. The app writes the similarity
// query itself:
//
//	hits, err := db.Query[Hit](ctx, d, `SELECT id FROM docs ORDER BY embedding <=> $1 LIMIT 10`, v)
//
// Migrate runs migration files, plain SQL, once each and in name order, and
// records each in the velocity_migrations table. The app's ./app db migrate
// and ./app db status, velocity's built-ins, run the files in the folder
// Config.Migrations names, database/migrations unless the app sets
// DBMigrations; velocity.SeedCommand gives db seed, which runs a Seed.
//
// A Factory makes sample rows from the app's defaults, usually built from
// package go.vel.build/velocity/fake, and inserts them, for a Seed and for
// tests; package go.vel.build/velocity/dbtest gives each test a database.
package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/dbhook"
	"go.vel.build/velocity/internal/registry"
)

// init gives package dbtest a transaction it rolls back itself, velocity
// the app's DB, and the tests a database opened by URL with no app.
func init() {
	dbhook.Begin = begin
	dbhook.New = newDB
	dbhook.Open = open
	dbhook.LockWait = &lockWait
}

// Config is the database's settings, which velocity.New reads from the
// app's DB fields. It refuses a field the database cannot use.
type Config struct {
	// URL names the database, such as postgres://user:password@host/name or
	// sqlite://app.db; its scheme picks the driver. It can hold a password,
	// so it prints as [secret].
	URL config.Secret
	// MaxOpenConns bounds the connections open at once.
	MaxOpenConns int
	// MaxIdleConns bounds the connections kept open while idle.
	MaxIdleConns int
	// ConnMaxLifetime is the longest a connection is used before it is
	// closed and opened again.
	ConnMaxLifetime time.Duration
	// Migrations is the folder of migration files db migrate and db status
	// read from disk, relative to the working directory.
	Migrations string
}

// DefaultConfig returns 25 connections, all kept when idle, each used for
// at most 30 minutes, with migrations in database/migrations. It names no
// URL: the app sets DBURL.
func DefaultConfig() Config {
	return Config{MaxOpenConns: 25, MaxIdleConns: 25, ConnMaxLifetime: 30 * time.Minute, Migrations: "database/migrations"}
}

// Engine is the database server a DB talks to.
type Engine uint8

// The engines a URL can name.
const (
	// Postgres is a Postgres server, named postgres://.
	Postgres Engine = iota + 1
	// SQLite is a SQLite file or memory database, named sqlite://.
	SQLite
)

// String returns postgres or sqlite.
func (e Engine) String() string {
	switch e {
	case Postgres:
		return "postgres"
	case SQLite:
		return "sqlite"
	}

	return fmt.Sprintf("Engine(%d)", uint8(e))
}

// ErrURL means the URL cannot be used.
var ErrURL = errors.New("db: bad URL")

// ErrNoDriver means no driver is registered for the URL's scheme.
var ErrNoDriver = errors.New("db: no driver")

// Driver opens the databases of one engine, such as the postgres driver.
type Driver interface {
	// Schemes returns the URL schemes it opens, such as postgres.
	Schemes() []string
	// Engine returns the engine it talks to.
	Engine() Engine
	// Open opens url and checks it answers. A non-nil release runs before the
	// pool closes; such a driver holds one connection for the pool's life,
	// added to MaxOpenConns.
	Open(ctx context.Context, url string) (pool *sql.DB, release func() error, err error)
	// Kind returns ErrUnique, ErrForeignKey, ErrNotNull or ErrCheck for a
	// constraint error of its engine, else nil.
	Kind(err error) error
}

// drivers is the drivers Register keeps, by scheme.
var drivers = registry.New[Driver]("db")

// known are the drivers that come with the framework, each in its own
// package under db, for the import hint.
var known = []string{"postgres", "sqlite"}

// aliases are the schemes a framework driver also opens, by its name.
var aliases = map[string]string{"postgresql": "postgres"}

// Register makes d available under each of its schemes; a driver
// package calls it in init. It panics when another driver has a scheme.
func Register(d Driver) {
	for _, scheme := range d.Schemes() {
		drivers.Add(scheme, d)
	}
}

// DB is a pool of connections to one database, safe for many goroutines.
// The app's DB connects on its first use, not when the app starts.
type DB struct {
	// on runs SQL on the pool, through lazy.
	on
	// lazy opens the pool on first use, and holds it.
	lazy *lazy
}

// lazy is a pool that opens on its first use: a failed open is tried again
// at the next use, and a closed one stays closed.
type lazy struct {
	// cfg names the database and bounds its pool.
	cfg Config
	// driver opens it, under scheme.
	driver Driver
	scheme string
	// mu guards pool, release, closed and opening.
	mu sync.Mutex
	// pool is the database/sql pool, nil until opened.
	pool *sql.DB
	// release, when not nil, runs before the pool closes.
	release func() error
	// closed reports whether Close ran.
	closed bool
	// opening is the open under way, or nil.
	opening *opening
}

// opening is one open of the pool, which every caller waits for.
type opening struct {
	// done is closed when the open ends; err is its error then.
	done chan struct{}
	err  error
	// cancel ends the open early, for Close.
	cancel context.CancelFunc
}

// newOpening returns an opening and the context it runs with, which keeps
// ctx's values and ends at openTimeout or by cancel.
func newOpening(ctx context.Context) (context.Context, *opening) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openTimeout)

	return ctx, &opening{done: make(chan struct{}), cancel: cancel}
}

// openTimeout bounds one open of the pool, whoever waits for it.
const openTimeout = 10 * time.Second

// ErrClosed means the DB was used after Close.
var ErrClosed = errors.New("db: closed")

// get returns the pool, opening it on first use. Callers wait for the open
// outside the lock, each up to its own ctx's end; the open itself is
// bounded by openTimeout, not by the caller that started it.
func (l *lazy) get(ctx context.Context) (*sql.DB, error) {
	// Take the pool, or join the open under way, or start one.
	l.mu.Lock()
	switch {
	case l.closed:
		l.mu.Unlock()
		return nil, ErrClosed
	case l.pool != nil:
		p := l.pool
		l.mu.Unlock()
		return p, nil
	}

	o := l.opening
	if o == nil {
		var octx context.Context
		octx, o = newOpening(ctx)
		l.opening = o
		go l.open(octx, o)
	}

	l.mu.Unlock()

	// Wait for it, up to ctx's end, then take what it left. A caller that
	// gives up gets its ctx's error as an open error.
	select {
	case <-o.done:
	case <-ctx.Done():
	}

	if err := ctx.Err(); err != nil {
		return nil, drivers.OpenError(l.scheme, err)
	}

	if o.err != nil {
		return nil, o.err
	}

	return l.get(ctx)
}

// open opens the pool for o, with the context of newOpening, and bounds it.
// A pool that opens after Close is closed at once.
func (l *lazy) open(ctx context.Context, o *opening) {
	// Open the pool.
	defer o.cancel()
	pool, release, err := l.driver.Open(ctx, l.cfg.URL.Reveal())

	// Hand it to the waiters, or the error.
	l.mu.Lock()
	defer l.mu.Unlock()
	defer close(o.done)
	l.opening = nil
	switch {
	case err != nil && l.closed && errors.Is(err, context.Canceled):
		o.err = ErrClosed
		return
	case err != nil:
		o.err = drivers.OpenError(l.scheme, err)
		return
	case l.closed:
		o.err = ErrClosed
		if release != nil {
			_ = release()
		}

		_ = pool.Close()
		return
	}

	// Bound it.
	held := 0
	if release != nil {
		held = 1
	}

	pool.SetMaxOpenConns(l.cfg.MaxOpenConns + held)
	pool.SetMaxIdleConns(l.cfg.MaxIdleConns)
	pool.SetConnMaxLifetime(l.cfg.ConnMaxLifetime)
	l.pool, l.release = pool, release
}

// QueryContext runs SQL that returns rows on the pool.
func (l *lazy) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	p, err := l.get(ctx)
	if err != nil {
		return nil, err
	}

	return p.QueryContext(ctx, query, args...)
}

// ExecContext runs SQL that returns no rows on the pool.
func (l *lazy) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	p, err := l.get(ctx)
	if err != nil {
		return nil, err
	}

	return p.ExecContext(ctx, query, args...)
}

// newDB returns the database cfg names, which connects on first use. It
// fails with the setting errors of cfg, or ErrNoDriver, and connects to
// nothing. velocity.New builds the app's DB with it, through dbhook.
func newDB(cfg Config) (*DB, error) {
	// Check the settings, so a bad one fails before a driver connects.
	scheme, err := check(cfg)
	if err != nil {
		return nil, err
	}

	d, ok := drivers.Get(scheme)
	if !ok {
		return nil, noDriver(scheme)
	}

	l := &lazy{cfg: cfg, driver: d, scheme: scheme}

	return &DB{r: l, driver: d, lazy: l}, nil
}

// open returns the database cfg names, connected and checked, for the
// framework's tests through dbhook.
func open(ctx context.Context, cfg Config) (*DB, error) {
	d, err := newDB(cfg)
	if err != nil {
		return nil, err
	}

	if _, err := d.lazy.get(ctx); err != nil {
		return nil, err
	}

	return d, nil
}

// check returns the URL's scheme, or the setting error for the first field
// of cfg the database cannot use.
func check(cfg Config) (string, error) {
	// The app names its database, and the scheme picks the driver.
	var errs []error
	scheme, _, ok := strings.Cut(cfg.URL.Reveal(), "://")
	switch {
	case cfg.URL == config.Secret{}:
		errs = append(errs, badURL(cfg.URL, "must be set"))
	case !ok || scheme == "":
		errs = append(errs, badURL(cfg.URL, "has no scheme: want scheme://..., such as postgres:// or sqlite://"))
	}

	// The pool needs room for a connection, and each one an end.
	if cfg.MaxOpenConns <= 0 {
		errs = append(errs, config.Invalid("db", "MaxOpenConns", cfg.MaxOpenConns, "must be above zero"))
	}

	if cfg.MaxIdleConns < 0 {
		errs = append(errs, config.Invalid("db", "MaxIdleConns", cfg.MaxIdleConns, "must not be below zero"))
	}

	if cfg.ConnMaxLifetime <= 0 {
		errs = append(errs, config.Invalid("db", "ConnMaxLifetime", cfg.ConnMaxLifetime, "must be above zero"))
	}

	if cfg.Migrations == "" {
		errs = append(errs, config.Invalid("db", "Migrations", cfg.Migrations, "must name a folder"))
	}

	if err := errors.Join(errs...); err != nil {
		return "", err
	}

	return scheme, nil
}

// badURL returns the setting error for url with reason, wrapping ErrURL.
func badURL(url config.Secret, reason string) error {
	e := config.Invalid("db", "URL", url, reason)
	e.Err = ErrURL

	return e
}

// noDriver returns the ErrNoDriver for scheme in the registry's words,
// naming the package to import when the framework has the driver.
func noDriver(scheme string) error {
	if name := cmp.Or(aliases[scheme], scheme); slices.Contains(known, name) {
		return fmt.Errorf("%w %s: import _ %q", ErrNoDriver, scheme, "go.vel.build/velocity/db/"+name)
	}

	return fmt.Errorf("%w %s: import a driver package for it; %s", ErrNoDriver, scheme, drivers.Imported())
}

// Engine returns the database d talks to.
func (d *DB) Engine() Engine { return d.driver.Engine() }

// Close closes the pool, if it opened; a later use fails with ErrClosed. It
// ends an open under way and waits for that, up to 10s. A memory database is
// gone after it.
func (d *DB) Close() error {
	// Mark it closed, then end an open under way and wait for it: it closes
	// the pool it may still bring.
	l := d.lazy
	l.mu.Lock()
	l.closed = true
	o := l.opening
	l.mu.Unlock()
	if o != nil {
		o.cancel()
		<-o.done
	}

	// Close the pool, if it opened.
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pool == nil {
		return nil
	}

	var err error
	if l.release != nil {
		err = l.release()
	}

	return errors.Join(err, l.pool.Close())
}

// Tx runs fn in a transaction, commits when fn returns nil, then runs the
// AfterCommit funcs. It rolls back when fn returns an error or panics, and
// the panic goes on after.
func (d *DB) Tx(ctx context.Context, fn func(tx *Tx) error) (err error) {
	// Begin. SQLite takes the write lock here, so two writers wait in turn.
	pool, err := d.lazy.get(ctx)
	if err != nil {
		return err
	}

	sqltx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return mapErr(d.driver, err)
	}

	// Roll back unless fn returned nil: on an error, a panic or a Goexit.
	done := false
	defer func() {
		if !done {
			err = errors.Join(err, ignoreDone(sqltx.Rollback()))
		}
	}()

	// Run fn, then commit.
	tx := &Tx{r: sqltx, driver: d.driver}
	if err := fn(tx); err != nil {
		return err
	}

	done = true
	if err := sqltx.Commit(); err != nil {
		return mapErr(d.driver, err)
	}

	// Run what waits on the commit, in the order it was added.
	tx.mu.Lock()
	after := tx.after
	tx.mu.Unlock()
	for _, f := range after {
		f()
	}

	return nil
}

// begin begins a transaction on d and returns it with the func that rolls
// it back, for package dbtest through dbhook. App code uses DB.Tx, which
// always ends the transaction.
func begin(ctx context.Context, d *DB) (*Tx, func() error, error) {
	pool, err := d.lazy.get(ctx)
	if err != nil {
		return nil, nil, err
	}

	sqltx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, mapErr(d.driver, err)
	}

	return &Tx{r: sqltx, driver: d.driver}, func() error { return ignoreDone(sqltx.Rollback()) }, nil
}

// ignoreDone drops the error of a rollback after the transaction ended.
func ignoreDone(err error) error {
	if errors.Is(err, sql.ErrTxDone) {
		return nil
	}

	return err
}

// Tx is a transaction, valid only inside the function DB.Tx runs.
type Tx struct {
	// on runs SQL in the database/sql transaction.
	on
	// mu guards after, which fn's goroutines may add to at once.
	mu sync.Mutex
	// after runs once the transaction commits.
	after []func()
}

// Engine returns the database tx runs on.
func (tx *Tx) Engine() Engine { return tx.driver.Engine() }

// AfterCommit runs f once the transaction commits, before DB.Tx returns,
// and never on a rollback, so never in a dbtest transaction. It is safe
// from many goroutines and panics when f is nil.
func (tx *Tx) AfterCommit(f func()) {
	if f == nil {
		panic("db: AfterCommit with a nil func")
	}

	tx.mu.Lock()
	tx.after = append(tx.after, f)
	tx.mu.Unlock()
}

// Querier runs SQL: a *DB, or a *Tx inside DB.Tx.
type Querier interface {
	// Engine returns the database the SQL runs on.
	Engine() Engine
	// query runs SQL that returns rows.
	query(ctx context.Context, query string, args []any) (*sql.Rows, error)
	// exec runs SQL that returns no rows.
	exec(ctx context.Context, query string, args []any) (sql.Result, error)
	// drv returns the driver that maps its errors.
	drv() Driver
}

// on runs SQL on r and maps its errors with the driver that opened its
// pool. It holds the Querier methods of DB, Tx and a migration connection.
type on struct {
	// r is a *sql.DB, *sql.Tx or *sql.Conn.
	r interface {
		QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
		ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	}
	// driver opened the pool.
	driver Driver
}

// query runs SQL that returns rows.
func (o on) query(ctx context.Context, query string, args []any) (*sql.Rows, error) {
	return o.r.QueryContext(ctx, query, args...)
}

// exec runs SQL that returns no rows.
func (o on) exec(ctx context.Context, query string, args []any) (sql.Result, error) {
	return o.r.ExecContext(ctx, query, args...)
}

// drv returns the driver that maps the errors.
func (o on) drv() Driver { return o.driver }
