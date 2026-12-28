package mcp

import (
	"context"
	"errors"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/tablefile"
)

// steps are the migrations of mcp's tables, mcp_approvals and
// mcp_agent_digests, oldest first. A release that changes them adds a
// step; mcp table writes the ones an app lacks. Times are Unix milliseconds, which both engines compare exactly.
var steps = []tablefile.Step{{
	Postgres: `-- Tool calls that wait for a person's approval: id names the approval,
-- call_key the call it is of. Written by mcp table.
CREATE TABLE mcp_approvals (
    id         text    PRIMARY KEY,
    call_key   text    NOT NULL UNIQUE,
    server     text    NOT NULL,
    owner      text    NOT NULL CHECK (owner <> ''),
    caller     text    NOT NULL,
    scopes     text    NOT NULL,
    tool       text    NOT NULL,
    input      text    NOT NULL,
    keyed      boolean NOT NULL,
    state      text    NOT NULL CHECK (state IN ('waiting', 'running', 'done', 'failed')),
    run_id     text,
    result     text,
    expires_at bigint  NOT NULL,
    created_at bigint  NOT NULL,
    claimed_at bigint
);

-- Each user's approvals of a server: the cap and Pending.
CREATE INDEX mcp_approvals_owner ON mcp_approvals (server, owner, state);

-- Approvals past their time: the trim.
CREATE INDEX mcp_approvals_expires ON mcp_approvals (expires_at);
`,
	SQLite: `-- Tool calls that wait for a person's approval: id names the approval,
-- call_key the call it is of. Written by mcp table.
CREATE TABLE mcp_approvals (
    id         TEXT    PRIMARY KEY,
    call_key   TEXT    NOT NULL UNIQUE,
    server     TEXT    NOT NULL,
    owner      TEXT    NOT NULL CHECK (owner <> ''),
    caller     TEXT    NOT NULL,
    scopes     TEXT    NOT NULL,
    tool       TEXT    NOT NULL,
    input      TEXT    NOT NULL,
    keyed      INTEGER NOT NULL CHECK (keyed IN (0, 1)),
    state      TEXT    NOT NULL CHECK (state IN ('waiting', 'running', 'done', 'failed')),
    run_id     TEXT,
    result     TEXT,
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    claimed_at INTEGER
);

-- Each user's approvals of a server: the cap and Pending.
CREATE INDEX mcp_approvals_owner ON mcp_approvals (server, owner, state);

-- Approvals past their time: the trim.
CREATE INDEX mcp_approvals_expires ON mcp_approvals (expires_at);
`,
}, {
	Postgres: `-- The tool definition each agent call waiting for a person was asked
-- with, by pause and call, so the call runs only if the definition is still the one shown.
-- Written by mcp table.
CREATE TABLE mcp_agent_digests (
    pause_id   text   NOT NULL,
    call_id    text   NOT NULL,
    digest     text   NOT NULL,
    created_at bigint NOT NULL,
    PRIMARY KEY (pause_id, call_id)
);

-- Digests past the pause lifetime: the prune.
CREATE INDEX mcp_agent_digests_created ON mcp_agent_digests (created_at);
`,
	SQLite: `-- The tool definition each agent call waiting for a person was asked
-- with, by pause and call, so the call runs only if the definition is still the one shown.
-- Written by mcp table.
CREATE TABLE mcp_agent_digests (
    pause_id   TEXT    NOT NULL,
    call_id    TEXT    NOT NULL,
    digest     TEXT    NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (pause_id, call_id)
);

-- Digests past the pause lifetime: the prune.
CREATE INDEX mcp_agent_digests_created ON mcp_agent_digests (created_at);
`,
}}

// approvalColumns reads every column of the mcp_approvals table, and none of
// its rows.
const approvalColumns = `SELECT id, call_key, server, owner, caller, scopes, tool, input, keyed, state, run_id, result, expires_at, created_at, claimed_at FROM mcp_approvals WHERE 1 = 0`

// errClash is the error for a database whose mcp_approvals table mcp did
// not make.
var errClash = errors.New("mcp table: this database already has a table named mcp_approvals that mcp did not make: it lacks mcp's columns. Rename that table, then run mcp table again; nothing was written")

// table writes into dir the steps of the mcp_approvals table the folder
// lacks, unless d has an mcp_approvals table of its own.
func table(ctx context.Context, d *db.DB, dir string) ([]string, error) {
	if d != nil {
		if err := checkClash(ctx, d); err != nil {
			return nil, err
		}
	}

	return tablefile.Write(dir, "mcp_approvals", steps)
}

// checkApprovals reads every column of the mcp_approvals table.
func checkApprovals(ctx context.Context, d *db.DB) error {
	return tablefile.Check(ctx, d, "mcp: table mcp_approvals is missing or lacks a column; run ./app mcp table, then ./app db migrate", func(ctx context.Context) error {
		_, err := db.Exec(ctx, d, approvalColumns)
		return err
	})
}

// checkDigests reads every column of the mcp_agent_digests table.
func checkDigests(ctx context.Context, d *db.DB) error {
	return tablefile.Check(ctx, d, "mcp: table mcp_agent_digests is missing or lacks a column; run ./app mcp table, then ./app db migrate", func(ctx context.Context) error {
		_, err := db.Exec(ctx, d, `SELECT pause_id, call_id, digest, created_at FROM mcp_agent_digests WHERE 1 = 0`)
		return err
	})
}

// checkClash fails when d has an mcp_approvals table without mcp's
// columns. One mcp made is fine: the folder's files say which steps it has.
func checkClash(ctx context.Context, d *db.DB) error {
	if _, err := db.Exec(ctx, d, `SELECT 1 FROM mcp_approvals WHERE 1 = 0`); err != nil {
		return nil
	}

	if _, err := db.Exec(ctx, d, approvalColumns); err != nil {
		return errClash
	}

	return nil
}
