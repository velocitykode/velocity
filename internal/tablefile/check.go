package tablefile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.vel.build/velocity/db"
)

// AtStart keeps check, the check of a package's tables, for the server's
// start: with an Open before Run it runs when app, a *velocity.App, serves,
// before any setup, and the server does not start if it fails. Once the app
// serves or runs a command, or with a nil app, it runs at once and AtStart
// returns its error. So the app's commands, db migrate among them, run on
// an empty database. Package velocity sets it in init.
var AtStart func(ctx context.Context, app any, check func(ctx context.Context) error) error

// CheckAll runs the checks AtStart kept for app, for a command that serves,
// such as mcp stdio or queue work, and
// returns their errors joined. Package velocity sets
// it in init.
var CheckAll func(ctx context.Context, app any) error

// Check runs read, which reads every column of a package's tables and none
// of their rows. When it fails it returns msg, which names the fix, with the
// cause; when q does not answer at all, only the cause.
func Check(ctx context.Context, q db.Querier, msg string, read func(ctx context.Context) error) error {
	// Read the tables.
	err := read(ctx)
	if err == nil {
		return nil
	}

	// A database that is down says nothing about its tables.
	if _, down := db.Exec(ctx, q, `SELECT 1`); down != nil {
		return fmt.Errorf("check the tables: %w", err)
	}

	return &noTable{msg: msg, err: err}
}

// noTable is Check's error for a table that is missing or lacks a column.
type noTable struct {
	msg string
	err error
}

// Error returns the message that names the fix, with the cause.
func (e *noTable) Error() string { return e.msg + ": " + e.err.Error() }

// Unwrap returns the cause.
func (e *noTable) Unwrap() error { return e.err }

// Missing reports whether err is the database's own for a table or a column
// that is not there, on either engine, and not yet Check's, which names the
// fix.
func Missing(err error) bool {
	if _, named := errors.AsType[*noTable](err); named || err == nil {
		return false
	}

	return slices.ContainsFunc([]string{"SQLSTATE 42P01", "SQLSTATE 42703", "no such table", "no such column", "has no column named"}, func(s string) bool {
		return strings.Contains(err.Error(), s)
	})
}
