package db

import (
	"context"
	"time"

	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/sqltext"
)

// Statement is the before event of an SQL statement from Query, Exec or
// Migrate's record keeping. A listener's error stops the statement and
// comes back from the call.
type Statement struct {
	// SQL is the statement as written, never its arguments.
	SQL string
	// Writes is false only for a statement that reads: it starts with
	// SELECT, WITH, VALUES, TABLE, SHOW or EXPLAIN and holds no word that
	// changes data or schema, SELECT ... FOR UPDATE and nextval included. So
	// put a column named like one, such as "copy", in double quotes.
	// It is true too when the quotes can be read in more than one way,
	// such as those of the SQLite name [a'].
	// It reads the words, not what a function does: SELECT of a function
	// that writes counts as a read. For a guarantee, make the database
	// itself read-only, such as with a Postgres role that cannot write.
	Writes bool
}

// StatementRan is the after event of an SQL statement that succeeded. It
// comes before the commit, so it can name a write later rolled back.
type StatementRan struct {
	// SQL is the statement with its literals replaced by ?, never its
	// arguments.
	SQL string
	// Engine is postgres or sqlite.
	Engine string
	// Duration is how long it ran.
	Duration time.Duration
}

// StatementFailed is the after event of an SQL statement that failed, when
// it runs, inside or outside a transaction.
type StatementFailed struct {
	// SQL is the statement with its literals replaced by ?.
	SQL string
	// Engine is postgres or sqlite.
	Engine string
	// Duration is how long it ran.
	Duration time.Duration
	// Error is how it failed: error, timeout or canceled, never the
	// message, which can hold a value.
	Error string
}

// MigrationFile is the before event of a migration file Migrate runs. A
// listener's error stops Migrate before the file runs.
type MigrationFile struct {
	// Name is the file's name, such as 0001_users.sql.
	Name string
	// SQL is the file's text.
	SQL string
}

// MigrationRan is the after event of a migration file that ran.
type MigrationRan struct {
	// Name is the file's name, such as 0001_users.sql.
	Name string
	// Duration is how long it ran.
	Duration time.Duration
}

// cleaned holds the cleaned text of each statement an event shows.
var cleaned sqltext.Cache

// The db event points.
var (
	queryCheck      = probe.NewBefore[Statement]()
	statementRan    = probe.NewAfter(func(e *StatementRan) { e.SQL = cleaned.Clean(e.SQL, e.Engine).Text })
	statementFailed = probe.NewAfter(func(e *StatementFailed) { e.SQL = cleaned.Clean(e.SQL, e.Engine).Text })
	migrationCheck  = probe.NewBefore[MigrationFile]()
	migrationRan    = probe.NewAfter[MigrationRan](nil)
)

// checkQuery runs the Statement listeners for query on q.
func checkQuery(ctx context.Context, q Querier, query string) error {
	if !queryCheck.On() {
		return nil
	}

	return queryCheck.Check(ctx, Statement{SQL: query, Writes: cleaned.Clean(query, q.Engine().String()).Writes})
}

// ranQuery emits StatementRan or StatementFailed for query on q, which started at
// start.
func ranQuery(ctx context.Context, q Querier, query string, start time.Time, err error) {
	switch {
	case err == nil && statementRan.On():
		statementRan.Emit(ctx, StatementRan{SQL: query, Engine: q.Engine().String(), Duration: time.Since(start)})
	case err != nil && statementFailed.On():
		statementFailed.Emit(ctx, StatementFailed{SQL: query, Engine: q.Engine().String(), Duration: time.Since(start), Error: probe.ErrorKind(err)})
	}
}

// watched reports whether a listener waits for a statement's end, so its
// start time is worth reading.
func watched() bool { return statementRan.On() || statementFailed.On() }
