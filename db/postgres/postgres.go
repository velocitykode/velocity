// Package postgres is the PostgreSQL driver for db. Importing this package
// registers the postgres driver; a postgres:// or postgresql:// DB URL
// selects it.
//
// It runs through pgx, and opens the URL as written. The session runs in
// UTC unless the URL sets timezone; times read back are in UTC either way. A
// # in the URL is refused, as a fragment would swallow the settings added
// after it: write a # in the password as %23.
//
// The error of a connection that fails names the host, the user and the
// database. For a URL that can be read in more than one way, such as one
// with a / in its password, it is a short text without them.
package postgres

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"go.vel.build/velocity/db"
)

func init() { db.Register(driver{}) }

// driver is the Postgres db.Driver.
type driver struct{}

// Schemes returns postgres and postgresql.
func (driver) Schemes() []string { return []string{"postgres", "postgresql"} }

// Engine returns db.Postgres.
func (driver) Engine() db.Engine { return db.Postgres }

// Open opens url and checks the server answers.
func (driver) Open(ctx context.Context, url string) (*sql.DB, func() error, error) {
	// Check the URL, then make the pool, which connects later; pgx reads the
	// URL then, so OpenConnector cannot fail.
	dsn, err := dsn(url)
	if err != nil {
		return nil, nil, err
	}

	c, _ := stdlib.GetDefaultDriver().(sqldriver.DriverContext).OpenConnector(dsn)
	if !isClear(url) {
		c = connector{c}
	}

	pool := sql.OpenDB(c)

	// Check the server answers.
	if err := pool.PingContext(ctx); err != nil {
		return nil, nil, errors.Join(err, pool.Close())
	}

	return pool, nil, nil
}

// dsn returns url with timezone=UTC and connect_timeout=10 added when it
// names none, or an error for a URL that holds a #. The timeout, in
// seconds, bounds each new connection, so a server that never answers
// cannot hold one.
func dsn(url string) (string, error) {
	// A fragment would swallow the settings added after it.
	if strings.Contains(url, "#") {
		return "", fmt.Errorf("%w: a postgres URL may not hold #; write a # in the password as %%23", db.ErrURL)
	}

	// Add each setting the URL does not name.
	_, query, _ := strings.Cut(url, "?")
	for _, kv := range [][2]string{{"timezone", "UTC"}, {"connect_timeout", "10"}} {
		if sets(query, kv[0]) {
			continue
		}

		sep := "?"
		if strings.Contains(url, "?") {
			sep = "&"
		}

		url += sep + kv[0] + "=" + kv[1]
	}

	return url, nil
}

// sets reports whether the URL query names the setting key, which Postgres
// reads in any case.
func sets(query, key string) bool {
	for kv := range strings.SplitSeq(query, "&") {
		if k, _, _ := strings.Cut(kv, "="); strings.EqualFold(k, key) {
			return true
		}
	}

	return false
}

// kinds are the SQLSTATE codes Kind maps:
// postgresql.org/docs/current/errcodes-appendix.html
var kinds = map[string]error{
	"23505": db.ErrUnique,
	"23503": db.ErrForeignKey,
	"23502": db.ErrNotNull,
	"23514": db.ErrCheck,
}

// Kind returns the db error a Postgres constraint error maps to, else nil.
func (driver) Kind(err error) error {
	if pe, ok := errors.AsType[*pgconn.PgError](err); ok {
		return kinds[pe.Code]
	}

	return nil
}
