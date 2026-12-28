package oauth

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.vel.build/velocity"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/tablefile"
)

// clientSteps are the oauth_clients table's migrations, oldest first. A
// release that changes the table adds a step.
var clientSteps = []tablefile.Step{{
	Postgres: `-- The clients the oauth Issuer knows. Written by oauth issuer-table.
CREATE TABLE oauth_clients (
    id            text        PRIMARY KEY,
    name          text        NOT NULL,
    uri           text        NOT NULL DEFAULT '',
    logo          text        NOT NULL DEFAULT '',
    redirect_uris text        NOT NULL,
    secret_hash   bytea,
    origin        text        NOT NULL CHECK (origin IN ('app', 'register', 'removed')),
    created_at    timestamptz NOT NULL DEFAULT now()
);
`,
	SQLite: `-- The clients the oauth Issuer knows. Written by oauth issuer-table.
CREATE TABLE oauth_clients (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL,
    uri           TEXT NOT NULL DEFAULT '',
    logo          TEXT NOT NULL DEFAULT '',
    redirect_uris TEXT NOT NULL,
    secret_hash   BLOB,
    origin        TEXT NOT NULL CHECK (origin IN ('app', 'register', 'removed')),
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f', 'now'))
);
`,
}}

// grantSteps are the oauth_grants table's migrations, oldest first.
var grantSteps = []tablefile.Step{{
	Postgres: `-- The grants of the oauth Issuer: codes and refresh state. Written by
-- oauth issuer-table.
CREATE TABLE oauth_grants (
    id                  text        PRIMARY KEY,
    user_id             text        NOT NULL,
    client_id           text        NOT NULL,
    client_name         text        NOT NULL DEFAULT '',
    resource            text        NOT NULL,
    scopes              text        NOT NULL,
    code_hash           bytea,
    code_expires_at     timestamptz,
    code_challenge      text,
    redirect_uri        text        NOT NULL,
    refresh_hash        bytea,
    refresh_prev_hash   bytea,
    refresh_replaced_at timestamptz,
    refresh_expires_at  timestamptz,
    created_at          timestamptz NOT NULL DEFAULT now(),
    used_at             timestamptz NOT NULL DEFAULT now()
);

-- Each user's grants, for Grants and RevokeAll.
CREATE INDEX oauth_grants_user ON oauth_grants (user_id);

-- Each client's grants, for RemoveClient.
CREATE INDEX oauth_grants_client ON oauth_grants (client_id);

-- The lookups of a code and a refresh token by hash.
CREATE INDEX oauth_grants_code ON oauth_grants (code_hash);
CREATE INDEX oauth_grants_refresh ON oauth_grants (refresh_hash);
CREATE INDEX oauth_grants_prev ON oauth_grants (refresh_prev_hash);
`,
	SQLite: `-- The grants of the oauth Issuer: codes and refresh state. Written by
-- oauth issuer-table.
CREATE TABLE oauth_grants (
    id                  TEXT PRIMARY KEY,
    user_id             TEXT NOT NULL,
    client_id           TEXT NOT NULL,
    client_name         TEXT NOT NULL DEFAULT '',
    resource            TEXT NOT NULL,
    scopes              TEXT NOT NULL,
    code_hash           BLOB,
    code_expires_at     TEXT,
    code_challenge      TEXT,
    redirect_uri        TEXT NOT NULL,
    refresh_hash        BLOB,
    refresh_prev_hash   BLOB,
    refresh_replaced_at TEXT,
    refresh_expires_at  TEXT,
    created_at          TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f', 'now')),
    used_at             TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f', 'now'))
);

-- Each user's grants, for Grants and RevokeAll.
CREATE INDEX oauth_grants_user ON oauth_grants (user_id);

-- Each client's grants, for RemoveClient.
CREATE INDEX oauth_grants_client ON oauth_grants (client_id);

-- The lookups of a code and a refresh token by hash.
CREATE INDEX oauth_grants_code ON oauth_grants (code_hash);
CREATE INDEX oauth_grants_refresh ON oauth_grants (refresh_hash);
CREATE INDEX oauth_grants_prev ON oauth_grants (refresh_prev_hash);
`,
}}

// The queries that read every column of each table, and none of its rows:
// the Issuer runs them to check its tables, and issuer-table to find a
// table of the same name the Issuer did not make.
const (
	clientColumns = `SELECT id, name, uri, logo, redirect_uris, secret_hash, origin, created_at FROM oauth_clients WHERE 1 = 0`
	grantColumns  = `SELECT id, user_id, client_id, client_name, resource, scopes, code_hash, code_expires_at, code_challenge, redirect_uri, refresh_hash, refresh_prev_hash, refresh_replaced_at, refresh_expires_at, created_at, used_at FROM oauth_grants WHERE 1 = 0`
)

// checkIssuer reads every column of the Issuer's tables, oauth_clients and
// oauth_grants.
func checkIssuer(ctx context.Context, d *db.DB) error {
	return tablefile.Check(ctx, d, "oauth: table oauth_clients or oauth_grants is missing or lacks a column; run ./app oauth issuer-table, then ./app db migrate", func(ctx context.Context) error {
		_, cerr := db.Exec(ctx, d, clientColumns)
		_, gerr := db.Exec(ctx, d, grantColumns)

		return errors.Join(cerr, gerr)
	})
}

// checkConnector reads every column of the Connector's tables, oauth_tokens
// and oauth_registrations.
func checkConnector(ctx context.Context, d *db.DB) error {
	return tablefile.Check(ctx, d, "oauth: table oauth_tokens or oauth_registrations is missing or lacks a column; run ./app oauth connector-table, then ./app db migrate", func(ctx context.Context) error {
		_, terr := db.Exec(ctx, d, tokenColumns)
		_, rerr := db.Exec(ctx, d, registrationColumns)

		return errors.Join(terr, rerr)
	})
}

// tokenSteps are the oauth_tokens table's migrations, oldest first.
var tokenSteps = []tablefile.Step{{
	Postgres: `-- The tokens the oauth Connector keeps for each owner and resource,
-- sealed. Written by oauth connector-table.
CREATE TABLE oauth_tokens (
    owner       text        NOT NULL,
    resource    text        NOT NULL,
    issuer      text        NOT NULL,
    client_id   text        NOT NULL,
    scopes      text        NOT NULL,
    access      text        NOT NULL,
    refresh     text,
    expires_at  timestamptz NOT NULL,
    lease_until timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (owner, resource)
);
`,
	SQLite: `-- The tokens the oauth Connector keeps for each owner and resource,
-- sealed. Written by oauth connector-table.
CREATE TABLE oauth_tokens (
    owner       TEXT NOT NULL,
    resource    TEXT NOT NULL,
    issuer      TEXT NOT NULL,
    client_id   TEXT NOT NULL,
    scopes      TEXT NOT NULL,
    access      TEXT NOT NULL,
    refresh     TEXT,
    expires_at  TEXT NOT NULL,
    lease_until TEXT,
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f', 'now')),
    updated_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f', 'now')),
    PRIMARY KEY (owner, resource)
);
`,
}}

// registrationSteps are the oauth_registrations table's migrations.
var registrationSteps = []tablefile.Step{{
	Postgres: `-- The clients RFC 7591 registered for the oauth Connector, one per
-- issuer, secrets sealed. Written by oauth connector-table.
CREATE TABLE oauth_registrations (
    issuer     text        PRIMARY KEY,
    client_id  text        NOT NULL,
    secret     text,
    created_at timestamptz NOT NULL DEFAULT now()
);
`,
	SQLite: `-- The clients RFC 7591 registered for the oauth Connector, one per
-- issuer, secrets sealed. Written by oauth connector-table.
CREATE TABLE oauth_registrations (
    issuer     TEXT PRIMARY KEY,
    client_id  TEXT NOT NULL,
    secret     TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f', 'now'))
);
`,
}}

// ownedTable is one table a command writes: its steps, and checks that a
// table of its name exists and has its columns.
type ownedTable struct {
	name        string
	steps       []tablefile.Step
	exists, own func(ctx context.Context, d *db.DB) error
}

// tableCommand is one oauth table command and the tables it writes, in
// order.
type tableCommand struct {
	name, role string
	tables     []ownedTable
}

// tableCommands are oauth issuer-table and oauth connector-table.
var tableCommands = []tableCommand{
	{"issuer-table", "Issuer", []ownedTable{
		{"oauth_clients", clientSteps, func(ctx context.Context, d *db.DB) error {
			_, err := db.Exec(ctx, d, `SELECT 1 FROM oauth_clients WHERE 1 = 0`)
			return err
		},
			func(ctx context.Context, d *db.DB) error { _, err := db.Exec(ctx, d, clientColumns); return err }},
		{"oauth_grants", grantSteps, func(ctx context.Context, d *db.DB) error {
			_, err := db.Exec(ctx, d, `SELECT 1 FROM oauth_grants WHERE 1 = 0`)
			return err
		},
			func(ctx context.Context, d *db.DB) error { _, err := db.Exec(ctx, d, grantColumns); return err }},
	}},
	{"connector-table", "Connector", []ownedTable{
		{"oauth_tokens", tokenSteps, func(ctx context.Context, d *db.DB) error {
			_, err := db.Exec(ctx, d, `SELECT 1 FROM oauth_tokens WHERE 1 = 0`)
			return err
		},
			func(ctx context.Context, d *db.DB) error { _, err := db.Exec(ctx, d, tokenColumns); return err }},
		{"oauth_registrations", registrationSteps, func(ctx context.Context, d *db.DB) error {
			_, err := db.Exec(ctx, d, `SELECT 1 FROM oauth_registrations WHERE 1 = 0`)
			return err
		},
			func(ctx context.Context, d *db.DB) error { _, err := db.Exec(ctx, d, registrationColumns); return err }},
	}},
}

// Commands returns the oauth table commands: oauth issuer-table and oauth
// connector-table write their migration files.
//
// Each writes its tables' migration files into --dir, default
// database/migrations, numbered after the last file there, only the steps
// the folder lacks: issuer-table oauth_clients and oauth_grants,
// connector-table oauth_tokens and oauth_registrations. With a database,
// each first refuses one that has a table of those names without its
// columns.
func Commands() []velocity.Command {
	cmds := make([]velocity.Command, len(tableCommands))
	for n, tc := range tableCommands {
		names := make([]string, len(tc.tables))
		for k, t := range tc.tables {
			names[k] = t.name
		}

		cmds[n] = velocity.Command{
			Group: "oauth", Name: tc.name, Help: "Write the " + strings.Join(names, " and ") + " tables' migration files.",
			Flags: []velocity.Flag{{Name: "dir", Help: "The migrations folder.", Value: true, Default: "database/migrations"}},
			Run: func(ctx context.Context, app *velocity.App, in velocity.Input) error {
				return tc.run(ctx, app, in)
			},
		}
	}

	return cmds
}

// run runs the command.
func (tc tableCommand) run(ctx context.Context, app *velocity.App, in velocity.Input) error {
	// Refuse tables of the app's own with the same names.
	if app.DB != nil {
		for _, t := range tc.tables {
			if t.exists(ctx, app.DB) == nil && t.own(ctx, app.DB) != nil {
				return fmt.Errorf("oauth %s: this database already has a table named %s that oauth did not make: it lacks the %s's columns. Rename that table, then run oauth %s again; nothing was written", tc.name, t.name, tc.role, tc.name)
			}
		}
	}

	// Write the steps the folder lacks, in order.
	var all []string
	dir := in.String("dir")
	var err error
	for _, t := range tc.tables {
		var wrote []string
		wrote, err = tablefile.Write(dir, t.name, t.steps)
		all = append(all, wrote...)
		if err != nil {
			break
		}
	}

	for _, name := range all {
		fmt.Fprintln(in.Out, "wrote", name)
	}

	if err == nil && len(all) == 0 {
		fmt.Fprintln(in.Out, "the oauth "+strings.ToLower(tc.role)+" tables' migration files are all there")
	}

	return err
}
