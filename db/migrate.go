package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
	"unicode"

	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/log"
)

// ErrChanged means a migration file changed after it ran.
var ErrChanged = errors.New("db: migration changed after it ran")

// ErrMigrationFiles means the migration files do not fit together.
var ErrMigrationFiles = errors.New("db: bad migration files")

// Migration is one migration file and whether it ran.
type Migration struct {
	// Name is the file name, such as 0001_users.sql.
	Name string
	// Hash is the SHA-256 of the file, in hex.
	Hash string
	// Ran reports whether the file ran.
	Ran bool
	// RanAt is when it ran, in UTC.
	RanAt time.Time
	// Ms is how long it ran, in milliseconds.
	Ms int64
	// Changed reports whether the file differs from the one that ran.
	Changed bool
	// sql is the file's text.
	sql string
}

// ledger makes the table that records each migration that ran.
const ledger = `CREATE TABLE IF NOT EXISTS velocity_migrations (
	name TEXT PRIMARY KEY,
	hash TEXT NOT NULL,
	ran_at TIMESTAMP NOT NULL,
	ms BIGINT NOT NULL
)`

// ranRow is a row of the ledger.
type ranRow struct {
	Name  string    `db:"name"`
	Hash  string    `db:"hash"`
	RanAt time.Time `db:"ran_at"`
	Ms    int64     `db:"ms"`
}

// Migrate runs the files in fsys not yet run on d, in name order, each in its
// own transaction with its row in velocity_migrations, and returns those it
// ran; NAME.sql runs on both engines, NAME.postgres.sql and NAME.sqlite.sql on
// one. It runs none when a ran file changed (ErrChanged) or a file holds
// ABORT, BEGIN, COMMIT, END, RELEASE, ROLLBACK, SAVEPOINT or START, and waits
// while another process migrates.
func Migrate(ctx context.Context, d *DB, fsys fs.FS) ([]Migration, error) {
	return migrate(ctx, d, fsys, func(Migration) {})
}

// migrate runs the pending files like Migrate and calls each after each one.
func migrate(ctx context.Context, d *DB, fsys fs.FS, each func(Migration)) (_ []Migration, err error) {
	// Read the files before touching the database.
	files, err := load(fsys, d.Engine())
	if err != nil {
		return nil, err
	}

	// Work on one connection, so the Postgres lock covers every step.
	pool, err := d.lazy.get(ctx)
	if err != nil {
		return nil, err
	}

	conn, err := pool.Conn(ctx)
	if err != nil {
		return nil, mapErr(d.driver, err)
	}
	defer conn.Close()

	// Wait for other processes to finish migrating. SQLite's write lock,
	// taken by each transaction, does the same there.
	q := &connQ{on{r: conn, driver: d.driver}}
	if d.Engine() == Postgres {
		wait, cancel := context.WithTimeout(ctx, lockWait)
		_, err := Exec(wait, q, `SELECT pg_advisory_lock(hashtext('velocity_migrations'))`)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("db: wait for the migration lock, up to %v: %w", lockWait, err)
		}

		// A connection a cancel broke is closed, which releases the lock.
		defer func() {
			_, uerr := Exec(context.WithoutCancel(ctx), q, `SELECT pg_advisory_unlock(hashtext('velocity_migrations'))`)
			if !errors.Is(uerr, driver.ErrBadConn) {
				err = errors.Join(err, uerr)
			}
		}()
	}

	// Make the ledger, then refuse to run anything if a file changed.
	if _, err := Exec(ctx, q, ledger); err != nil {
		return nil, err
	}

	ran, err := ranRows(ctx, q)
	if err != nil {
		return nil, err
	}

	for _, f := range files {
		if r, ok := ran[f.Name]; ok && r.Hash != f.Hash {
			return nil, fmt.Errorf("%w: %s changed after it ran", ErrChanged, f.Name)
		}
	}

	// Run each pending file in its own transaction.
	var done []Migration
	for _, f := range files {
		if _, ok := ran[f.Name]; ok {
			continue
		}

		m, ok, err := runFile(ctx, d, conn, f)
		if err != nil {
			return done, err
		}

		if ok {
			done = append(done, m)
			each(m)
		}
	}

	return done, nil
}

// runFile runs f and writes its ledger row in one transaction on conn. It
// reports false when another process ran f first.
func runFile(ctx context.Context, d *DB, conn *sql.Conn, f Migration) (Migration, bool, error) {
	// Begin; SQLite takes the write lock here.
	sqltx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return f, false, fmt.Errorf("%s: %w", f.Name, mapErr(d.driver, err))
	}
	defer sqltx.Rollback()

	// Bound each lock the file waits for on Postgres, so DDL queued behind
	// a long read cannot hold the app's queries queued behind it. Then skip
	// the file if another process ran it while this one waited.
	tx := &Tx{r: sqltx, driver: d.driver}
	if d.Engine() == Postgres {
		_, err = Exec(ctx, tx, `SET LOCAL lock_timeout = '10s'`)
	}

	var rows []ranRow
	if err == nil {
		rows, err = Query[ranRow](ctx, tx, `SELECT name, hash, ran_at, ms FROM velocity_migrations WHERE name = $1`, f.Name)
	}

	switch {
	case err != nil:
		return f, false, fmt.Errorf("%s: %w", f.Name, err)
	case len(rows) == 1 && rows[0].Hash != f.Hash:
		return f, false, fmt.Errorf("%w: %s changed after it ran", ErrChanged, f.Name)
	case len(rows) == 1:
		return f, false, nil
	}

	// Let the MigrationFile listeners stop it.
	if migrationCheck.On() {
		if err := migrationCheck.Check(ctx, MigrationFile{Name: f.Name, SQL: f.sql}); err != nil {
			return f, false, fmt.Errorf("%s: %w", f.Name, err)
		}
	}

	// Run the file inside its span, then record it and commit.
	start := time.Now()
	op := probe.Start(ctx, probe.DB, f.sql, engineName(tx), nil)
	_, err = tx.exec(ctx, f.sql, nil)
	op.End(0, err)
	if err != nil {
		return f, false, fmt.Errorf("%s: %w", f.Name, mapErr(d.driver, err))
	}

	f.Ran, f.RanAt, f.Ms = true, start.UTC().Truncate(time.Microsecond), time.Since(start).Milliseconds()
	_, err = Exec(ctx, tx, `INSERT INTO velocity_migrations (name, hash, ran_at, ms) VALUES ($1, $2, $3, $4)`, f.Name, f.Hash, f.RanAt, f.Ms)
	if err == nil {
		err = mapErr(d.driver, sqltx.Commit())
	}

	if err != nil {
		return f, false, fmt.Errorf("%s: %w", f.Name, err)
	}

	// Tell the MigrationRan listeners.
	if migrationRan.On() {
		migrationRan.Emit(ctx, MigrationRan{Name: f.Name, Duration: time.Since(start)})
	}

	return f, true, nil
}

// Status returns each migration file in fsys for d's engine, in name order,
// with whether it ran on d and whether it changed after. It changes nothing.
func Status(ctx context.Context, d *DB, fsys fs.FS) ([]Migration, error) {
	// Read the files.
	files, err := load(fsys, d.Engine())
	if err != nil {
		return nil, err
	}

	// Without a ledger, nothing ran. Ask the engine's own catalog.
	q := constant(`SELECT count(*) > 0 FROM sqlite_master WHERE type = 'table' AND name = 'velocity_migrations'`)
	if d.Engine() == Postgres {
		q = `SELECT to_regclass('velocity_migrations') IS NOT NULL`
	}

	found, err := Query[bool](ctx, d, q)
	if err != nil || !found[0] {
		return files, err
	}

	// Mark each file that ran.
	ran, err := ranRows(ctx, d)
	if err != nil {
		return nil, err
	}

	for i, f := range files {
		if r, ok := ran[f.Name]; ok {
			files[i].Ran, files[i].RanAt, files[i].Ms, files[i].Changed = true, r.RanAt, r.Ms, r.Hash != f.Hash
		}
	}

	return files, nil
}

// ranRows returns the ledger's rows by name.
func ranRows(ctx context.Context, q Querier) (map[string]ranRow, error) {
	rows, err := Query[ranRow](ctx, q, `SELECT name, hash, ran_at, ms FROM velocity_migrations`)
	if err != nil {
		return nil, err
	}

	ran := map[string]ranRow{}
	for _, r := range rows {
		ran[r.Name] = r
	}

	return ran, nil
}

// lockWait bounds the wait for another process's migrations on Postgres.
// Tests shorten it through dbhook.
var lockWait = 60 * time.Second

// maxMigration is the largest migration file load reads, in bytes.
const maxMigration = 16 << 20

// readMigration returns the file name in fsys, refusing one over 16 MiB.
func readMigration(fsys fs.FS, name string) ([]byte, error) {
	// Open the file.
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}

	defer f.Close()

	// Read one byte past the most, to see a file that is longer.
	b, err := io.ReadAll(io.LimitReader(f, maxMigration+1))
	if err == nil && len(b) > maxMigration {
		err = fmt.Errorf("%w: %s is over 16 MiB", ErrMigrationFiles, name)
	}

	if err != nil {
		return nil, err
	}

	return b, nil
}

// load returns the migration files in fsys that run on engine, in name
// order, or an error when they do not fit together.
func load(fsys fs.FS, engine Engine) ([]Migration, error) {
	// List the .sql files at the top of fsys.
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}

	// Group the files by name, without the engine and the extension.
	type group struct{ shared, postgres, sqlite string }
	groups := map[string]*group{}
	for _, e := range entries {
		base, ok := strings.CutSuffix(e.Name(), ".sql")
		if e.IsDir() || !ok {
			continue
		}

		// db status prints the name, so it may not drive the terminal.
		if strings.ContainsFunc(e.Name(), func(r rune) bool { return !unicode.IsPrint(r) }) {
			return nil, fmt.Errorf("%w: %q has a character status cannot print, such as a control character", ErrMigrationFiles, e.Name())
		}

		// Take the engine off the name, then file it in its name's group.
		only := ""
		if b, ok := strings.CutSuffix(base, ".postgres"); ok {
			base, only = b, "postgres"
		} else if b, ok := strings.CutSuffix(base, ".sqlite"); ok {
			base, only = b, "sqlite"
		}

		g := groups[base]
		if g == nil {
			g = &group{}
			groups[base] = g
		}

		switch only {
		case "postgres":
			g.postgres = e.Name()
		case "sqlite":
			g.sqlite = e.Name()
		default:
			g.shared = e.Name()
		}
	}

	// Pick each name's file for engine, then read it.
	var files []Migration
	for _, base := range slices.Sorted(maps.Keys(groups)) {
		g := groups[base]
		name := g.shared
		switch {
		case g.shared != "" && (g.postgres != "" || g.sqlite != ""):
			return nil, fmt.Errorf("%w: %s has both a shared file and an engine file", ErrMigrationFiles, base)
		case g.shared == "" && (g.postgres == "" || g.sqlite == ""):
			return nil, fmt.Errorf("%w: %s needs both %s.postgres.sql and %s.sqlite.sql", ErrMigrationFiles, base, base, base)
		case g.shared == "" && engine == Postgres:
			name = g.postgres
		case g.shared == "":
			name = g.sqlite
		}

		b, err := readMigration(fsys, name)
		if err != nil {
			return nil, err
		}

		// A file runs in its own transaction, so it may not end that one.
		if w, line, ok := txStatement(string(b), engine); ok {
			return nil, fmt.Errorf("%w: %s has %s at line %d; each file runs in its own transaction, so it may not hold ABORT, BEGIN, COMMIT, END, RELEASE, ROLLBACK, SAVEPOINT or START", ErrMigrationFiles, name, w, line)
		}

		sum := sha256.Sum256(b)
		files = append(files, Migration{Name: name, Hash: hex.EncodeToString(sum[:]), sql: string(b)})
	}

	return files, nil
}

// connQ runs SQL on one connection of the pool.
type connQ struct {
	// on runs SQL on the connection.
	on
}

// Engine returns the database the connection talks to.
func (c *connQ) Engine() Engine { return c.driver.Engine() }

// Migrations are an app's migration files and the way to open their
// database, as velocity's db migrate, db status and db seed use them.
type Migrations struct {
	// open opens the database, at the first Migrate or Status.
	open func(ctx context.Context) (*DB, error)
	// fsys holds the files.
	fsys fs.FS
	// mu guards db and opening.
	mu sync.Mutex
	// db is the database open returned, or nil before it ran.
	db *DB
	// opening is the open under way, or nil.
	opening *opening
}

// NewMigrations returns the migration files in fsys for the database open
// opens. It calls open only when a migration command runs, and Close closes
// what open returned.
func NewMigrations(open func(ctx context.Context) (*DB, error), fsys fs.FS) *Migrations {
	return &Migrations{open: open, fsys: fsys}
}

// conn returns the database, opening it on first use. Callers wait for
// the open outside the lock, each up to its own ctx's end; the open itself
// is bounded by openTimeout.
func (m *Migrations) conn(ctx context.Context) (*DB, error) {
	// Take the database, or join the open under way, or start one.
	m.mu.Lock()
	if d := m.db; d != nil {
		m.mu.Unlock()
		return d, nil
	}

	o := m.opening
	if o == nil {
		var octx context.Context
		octx, o = newOpening(ctx)
		m.opening = o
		go m.openDB(octx, o)
	}

	m.mu.Unlock()

	// Wait for it, up to ctx's end, then take what it left.
	select {
	case <-o.done:
	case <-ctx.Done():
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if o.err != nil {
		return nil, o.err
	}

	return m.conn(ctx)
}

// openDB runs open for o, with the context of newOpening, and keeps what it
// returns.
func (m *Migrations) openDB(ctx context.Context, o *opening) {
	// Open the database.
	defer o.cancel()
	d, err := m.open(ctx)

	// Hand it to the waiters, or the error.
	m.mu.Lock()
	defer m.mu.Unlock()
	defer close(o.done)
	m.opening = nil
	o.err = err
	if err == nil {
		m.db = d
	}
}

// Close closes the database, if open opened it. It ends an open under way
// and waits for that, up to 10s.
func (m *Migrations) Close() error {
	// End an open under way and wait for it, so what it may still bring is
	// closed too.
	m.mu.Lock()
	o := m.opening
	m.mu.Unlock()
	if o != nil {
		o.cancel()
		<-o.done
	}

	// Close the database, if it opened.
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db == nil {
		return nil
	}

	err := m.db.Close()
	m.db = nil

	return err
}

// Migrate runs the pending files like the function Migrate and logs each
// file that ran, then how many ran.
func (m *Migrations) Migrate(ctx context.Context, l *log.Logger) error {
	d, err := m.conn(ctx)
	if err != nil {
		return err
	}

	done, err := migrate(ctx, d, m.fsys, func(f Migration) {
		l.Info(ctx, "migrated", "file", f.Name, "ms", f.Ms)
	})
	if err != nil {
		return err
	}

	l.Info(ctx, "migrations done", "ran", len(done))

	return nil
}

// Status writes each file to w as ran or changed, with the time it ran in
// UTC, or as pending. With no files it writes no migrations.
func (m *Migrations) Status(ctx context.Context, w io.Writer) error {
	d, err := m.conn(ctx)
	if err != nil {
		return err
	}

	files, err := Status(ctx, d, m.fsys)
	if err != nil {
		return err
	}

	// One line per file, in columns.
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	for _, f := range files {
		switch {
		case f.Changed:
			fmt.Fprintf(tw, "%s\tchanged\t%s\n", f.Name, f.RanAt.Format(time.DateTime)+" UTC")
		case f.Ran:
			fmt.Fprintf(tw, "%s\tran\t%s\n", f.Name, f.RanAt.Format(time.DateTime)+" UTC")
		default:
			fmt.Fprintf(tw, "%s\tpending\n", f.Name)
		}
	}

	if len(files) == 0 {
		fmt.Fprintln(tw, "no migrations")
	}

	return tw.Flush()
}
