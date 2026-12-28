package apikey

import (
	"context"
	"errors"
	"fmt"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/tablefile"
)

// steps are the api_keys table's migrations, oldest first. A release that
// changes the table adds a step; apikey table writes the ones an app lacks.
var steps = []tablefile.Step{{
	Postgres: `-- The API keys auth/apikey checks. Written by apikey table.
CREATE TABLE api_keys (
    id           text        PRIMARY KEY,
    user_id      text        NOT NULL,
    name         text        NOT NULL,
    hash         bytea       NOT NULL,
    kind         text        NOT NULL DEFAULT 'user' CHECK (kind IN ('user', 'service', 'agent')),
    actor        text        NOT NULL DEFAULT '',
    scopes       text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz,
    expires_at   timestamptz
);

-- Each user's keys, for List and RevokeAll.
CREATE INDEX api_keys_user ON api_keys (user_id);
`,
	SQLite: `-- The API keys auth/apikey checks. Written by apikey table.
CREATE TABLE api_keys (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL,
    name         TEXT NOT NULL,
    hash         BLOB NOT NULL,
    kind         TEXT NOT NULL DEFAULT 'user' CHECK (kind IN ('user', 'service', 'agent')),
    actor        TEXT NOT NULL DEFAULT '',
    scopes       TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f', 'now')),
    last_used_at TEXT,
    expires_at   TEXT
);

-- Each user's keys, for List and RevokeAll.
CREATE INDEX api_keys_user ON api_keys (user_id);
`,
}}

// Commands returns the apikey command group, on app.DB:
//
//   - apikey table writes the api_keys table's migration files into --dir,
//     default database/migrations, numbered after the last file there. It
//     writes only the steps the folder lacks and never replaces a file. With
//     a database, it first refuses one whose api_keys table
//     auth/apikey did not make.
func Commands() []velocity.Command {
	return []velocity.Command{{
		Group: "apikey", Name: "table", Help: "Write the api_keys table's migration files.",
		Flags: []velocity.Flag{{Name: "dir", Help: "The migrations folder.", Value: true, Default: "database/migrations"}},
		Run: func(ctx context.Context, app *velocity.App, in velocity.Input) error {
			return table(ctx, app, in)
		},
	}}
}

// table runs apikey table.
func table(ctx context.Context, app *velocity.App, in velocity.Input) error {
	// Refuse an api_keys table of the app's own.
	if app.DB != nil {
		if err := checkClash(ctx, app.DB); err != nil {
			return err
		}
	}

	// Write the steps the folder lacks.
	wrote, err := tablefile.Write(in.String("dir"), "api_keys", steps)
	for _, name := range wrote {
		fmt.Fprintln(in.Out, "wrote", name)
	}

	if err == nil && len(wrote) == 0 {
		fmt.Fprintln(in.Out, "the api_keys table's migration files are all there")
	}

	return err
}

// ownTable reads none of the api_keys rows, only the columns every step of
// the table has: it fails on an api_keys table auth/apikey did not make.
const ownTable = `SELECT id, user_id, name, hash, kind, actor, scopes, created_at, last_used_at, expires_at FROM api_keys WHERE 1 = 0`

// errClash is the error for a database whose api_keys table auth/apikey did
// not make.
var errClash = errors.New("apikey table: this database already has a table named api_keys that auth/apikey did not make: it lacks the key columns. Rename that table, then run apikey table again; nothing was written")

// checkClash fails when d has an api_keys table without the key columns.
// One auth/apikey made is fine: the folder's files say which steps it has.
func checkClash(ctx context.Context, d *db.DB) error {
	// No api_keys table at all: nothing clashes.
	if _, err := db.Exec(ctx, d, `SELECT 1 FROM api_keys WHERE 1 = 0`); err != nil {
		return nil
	}

	if _, err := db.Exec(ctx, d, ownTable); err != nil {
		return errClash
	}

	return nil
}
