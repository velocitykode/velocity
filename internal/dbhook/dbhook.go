// Package dbhook lets package dbtest begin a transaction that it ends
// itself, which db keeps out of its public API so app code cannot leave
// one open, lets velocity build the app's DB, and lets the framework's tests
// open a database by URL with no app.
package dbhook

// Begin is a func(context.Context, *db.DB) (*db.Tx, func() error, error), set
// by db in init, that begins a transaction and returns it with its rollback.
// It is typed any because db imports this package.
var Begin any

// New is a func(db.Config) (*db.DB, error), which db sets in init. It
// returns the database cfg names, which connects on first use; velocity.New
// builds the app's DB with it.
var New any

// Open is a func(context.Context, db.Config) (*db.DB, error), set by db in
// init, that opens the database cfg names and checks it answers, for tests.
var Open any

// LockWait is a *time.Duration, set by db in init: the most Migrate waits
// for another process's migration lock on Postgres. Tests shorten it.
var LockWait any
