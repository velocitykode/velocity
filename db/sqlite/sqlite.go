// Package sqlite is the SQLite driver for db. Importing this package
// registers the sqlite driver; a sqlite:// DB URL selects it.
//
// It runs through modernc.org/sqlite, pure Go with no cgo. It opens
// sqlite://path, a file, or sqlite://:memory:, a new memory database for
// each Open. A ?, # or % in a path is written %3F, %23 or %25; a raw ? or #,
// or a file: prefix, is refused, so the URL adds no settings. A new file is
// made readable by its owner alone, and SQLite gives its -wal and -shm files
// the same mode.
//
// Every connection has foreign keys on, a 5 s wait for a lock, the write
// lock taken at BEGIN, and times written in SQLite's own format; a file also
// has write-ahead logging.
//
// Every connection also has pgvector's functions over db.Vector BLOBs, by
// the same names and values: cosine_distance, l2_distance, inner_product
// and vector_dims. They take a db.Vector argument only, not text, and give
// NULL for NULL; cosine_distance gives NULL for an all-zero vector, where
// pgvector gives NaN, so order by it with NULLS LAST. SQLite has no vector
// index: each call reads every row it is given, so narrow them with WHERE.
//
//	SELECT id, cosine_distance(embedding, $1) AS distance FROM docs ORDER BY distance NULLS LAST LIMIT 10
package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	neturl "net/url"
	"os"
	"strings"

	"modernc.org/sqlite"

	"go.vel.build/velocity/db"
)

func init() { db.Register(driver{}) }

// driver is the SQLite db.Driver.
type driver struct{}

// settings are the settings of every connection, as the package doc lists.
const settings = "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate&_time_format=sqlite"

// fileSettings are the settings a file adds: write-ahead logging, which lets
// reads run during a write.
const fileSettings = "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"

// uriEscape writes a path as a SQLite file: URI path, so a ?, # or % in it
// stays part of the name.
var uriEscape = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

// Schemes returns sqlite.
func (driver) Schemes() []string { return []string{"sqlite"} }

// Engine returns db.SQLite.
func (driver) Engine() db.Engine { return db.SQLite }

// Open opens url and checks the database answers. A memory database keeps
// one connection for its whole life, as it ends with the last one; the
// release Open returns closes it.
func (driver) Open(ctx context.Context, url string) (*sql.DB, func() error, error) {
	// Read the path from the URL.
	path, memory, err := parse(url)
	if err != nil {
		return nil, nil, err
	}

	// A memory database is new each time, under a name no one can guess.
	if memory {
		pool, _ := sql.Open("sqlite", "file:/"+rand.Text()+"?vfs=memdb&"+settings)
		pin, err := pool.Conn(ctx)
		if err != nil {
			return nil, nil, errors.Join(err, pool.Close())
		}

		return pool, pin.Close, nil
	}

	// Make a new file readable by its owner alone, then open and check it.
	if err := createFile(path); err != nil {
		return nil, nil, err
	}

	pool, _ := sql.Open("sqlite", "file:"+uriEscape.Replace(path)+"?"+settings+fileSettings)
	if err := pool.PingContext(ctx); err != nil {
		return nil, nil, errors.Join(err, pool.Close())
	}

	return pool, nil, nil
}

// parse returns the path url names, or whether it is a memory database. A
// raw ? or # is refused, as is a file: prefix.
func parse(url string) (string, bool, error) {
	raw, _ := strings.CutPrefix(url, "sqlite://")
	path, err := neturl.PathUnescape(raw)
	switch {
	case raw == "" || strings.ContainsAny(raw, "?#") || strings.HasPrefix(raw, "file:"):
		return "", false, fmt.Errorf("%w: want sqlite://path, without file:, ? or #; write a ?, # or %% in the path as %%3F, %%23 or %%25", db.ErrURL)
	case err != nil:
		return "", false, fmt.Errorf("%w: %w", db.ErrURL, err)
	}

	return path, path == ":memory:", nil
}

// createFile makes the file at path with mode 0600, unless it exists.
func createFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}

	if err != nil {
		return err
	}

	return f.Close()
}

// kinds are the extended result codes Kind maps: sqlite.org/rescode.html
var kinds = map[int]error{
	1555: db.ErrUnique, // SQLITE_CONSTRAINT_PRIMARYKEY
	2067: db.ErrUnique, // SQLITE_CONSTRAINT_UNIQUE
	787:  db.ErrForeignKey,
	1299: db.ErrNotNull,
	275:  db.ErrCheck,
}

// Kind returns the db error a SQLite constraint error maps to, else nil.
func (driver) Kind(err error) error {
	if se, ok := errors.AsType[*sqlite.Error](err); ok {
		return kinds[se.Code()]
	}

	return nil
}
