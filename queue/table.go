package queue

import (
	"context"
	"errors"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/tablefile"
)

// steps are the jobs table's migrations, oldest first. A release that
// changes the table adds a step; queue table writes the ones an app lacks.
var steps = []tablefile.Step{{
	Postgres: `-- The jobs Queue.Push adds and the workers run. Written by queue table.
CREATE TABLE jobs (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    queue       text        NOT NULL DEFAULT 'default',
    name        text        NOT NULL,
    payload     jsonb       NOT NULL,
    state       text        NOT NULL DEFAULT 'ready' CHECK (state IN ('ready', 'running', 'failed')),
    attempts    integer     NOT NULL DEFAULT 0,
    run_at      timestamptz NOT NULL DEFAULT now(),
    traceparent text        NOT NULL DEFAULT '',
    tracestate  text        NOT NULL DEFAULT '',
    last_error  text        NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    failed_at   timestamptz
);

-- Due jobs of each queue, oldest first: the claim's scan.
CREATE INDEX jobs_due ON jobs (queue, run_at, id) WHERE state <> 'failed';
`,
	SQLite: `-- The jobs Queue.Push adds and the workers run. Written by queue table.
CREATE TABLE jobs (
    id          INTEGER PRIMARY KEY,
    queue       TEXT    NOT NULL DEFAULT 'default',
    name        TEXT    NOT NULL,
    payload     TEXT    NOT NULL,
    state       TEXT    NOT NULL DEFAULT 'ready' CHECK (state IN ('ready', 'running', 'failed')),
    attempts    INTEGER NOT NULL DEFAULT 0,
    run_at      TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f', 'now')),
    traceparent TEXT    NOT NULL DEFAULT '',
    tracestate  TEXT    NOT NULL DEFAULT '',
    last_error  TEXT    NOT NULL DEFAULT '',
    created_at  TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f', 'now')),
    failed_at   TEXT
);

-- Due jobs of each queue, oldest first: the claim's scan.
CREATE INDEX jobs_due ON jobs (queue, run_at, id) WHERE state <> 'failed';
`,
}}

// writeTable writes into dir the steps its migration files lack, each as
// a postgres and a sqlite file numbered after the last file there, and
// returns the names it wrote.
func writeTable(dir string) ([]string, error) { return tablefile.Write(dir, "jobs", steps) }

// errClash is the error for a database whose jobs table the queue did not
// make.
var errClash = errors.New("queue table: this database already has a table named jobs that the queue did not make: it lacks the queue's columns. Rename that table, then run queue table again; nothing was written")

// checkClash fails when d has a jobs table without the queue's columns. A
// jobs table the queue made is fine: the folder's files say which steps
// it has.
func checkClash(ctx context.Context, d *db.DB) error {
	// No jobs table at all: nothing clashes.
	if _, err := db.Exec(ctx, d, `SELECT 1 FROM jobs WHERE 1 = 0`); err != nil {
		return nil
	}

	if _, err := db.Exec(ctx, d, ownTable); err != nil {
		return errClash
	}

	return nil
}
