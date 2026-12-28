package sse

import (
	"context"
	"errors"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/tablefile"
)

// steps are the sse_events table's migrations, oldest first. A release
// that changes the table adds a step; sse table writes the ones an app
// lacks.
var steps = []tablefile.Step{{
	Postgres: `-- The events Hub.Publish adds for the database driver. Written by sse table.
CREATE TABLE sse_events (
    id         bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    xid        xid8        NOT NULL DEFAULT pg_current_xact_id(),
    channel    text        NOT NULL,
    name       text        NOT NULL DEFAULT '',
    data       text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Events in commit order: the read every process makes each poll.
CREATE INDEX sse_events_order ON sse_events (xid, id);

-- Events past their time: the trim.
CREATE INDEX sse_events_created ON sse_events (created_at);
`,
	SQLite: `-- The events Hub.Publish adds for the database driver. Written by sse table.
-- AUTOINCREMENT never takes an id back, so a trim cannot reuse one.
CREATE TABLE sse_events (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    channel    TEXT NOT NULL,
    name       TEXT NOT NULL DEFAULT '',
    data       TEXT NOT NULL,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f', 'now'))
);

-- Events past their time: the trim.
CREATE INDEX sse_events_created ON sse_events (created_at);
`,
}}

// writeTable writes into dir the steps its migration files lack, each as
// a postgres and a sqlite file numbered after the last file there, and
// returns the names it wrote.
func writeTable(dir string) ([]string, error) { return tablefile.Write(dir, "sse_events", steps) }

// errClash is the error for a database whose sse_events table the hub did
// not make.
var errClash = errors.New("sse table: this database already has a table named sse_events that the hub did not make: it lacks the hub's columns. Rename that table, then run sse table again; nothing was written")

// checkClash fails when d has an sse_events table without the hub's
// columns. One the hub made is fine: the folder's files say which steps it
// has.
func checkClash(ctx context.Context, d *db.DB) error {
	// No sse_events table at all: nothing clashes.
	if _, err := db.Exec(ctx, d, `SELECT 1 FROM sse_events WHERE 1 = 0`); err != nil {
		return nil
	}

	if _, err := db.Exec(ctx, d, `SELECT id, channel, name, data, created_at FROM sse_events WHERE 1 = 0`); err != nil {
		return errClash
	}

	return nil
}
