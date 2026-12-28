package ai

import (
	"context"
	"errors"
	"fmt"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/tablefile"
)

// steps are the ai_pauses table's migrations, oldest first. A release that
// changes the table adds a step; ai table writes the ones an app lacks.
// Times are Unix milliseconds, which both engines compare exactly.
var steps = []tablefile.Step{{
	Postgres: `-- Turns paused for a person's approval. Written by ai table.
CREATE TABLE ai_pauses (
    id         text   PRIMARY KEY,
    agent      text   NOT NULL,
    owner      text   NOT NULL CHECK (owner <> ''),
    state      text   NOT NULL CHECK (state IN ('waiting', 'running', 'done', 'failed')),
    body       text   NOT NULL,
    expires_at bigint NOT NULL,
    created_at bigint NOT NULL,
    claimed_at bigint
);

-- Pauses past their time: the trim.
CREATE INDEX ai_pauses_expires ON ai_pauses (expires_at);
`,
	SQLite: `-- Turns paused for a person's approval. Written by ai table.
CREATE TABLE ai_pauses (
    id         TEXT    PRIMARY KEY,
    agent      TEXT    NOT NULL,
    owner      TEXT    NOT NULL CHECK (owner <> ''),
    state      TEXT    NOT NULL CHECK (state IN ('waiting', 'running', 'done', 'failed')),
    body       TEXT    NOT NULL,
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    claimed_at INTEGER
);

-- Pauses past their time: the trim.
CREATE INDEX ai_pauses_expires ON ai_pauses (expires_at);
`,
}}

// errClash is the error for a database whose ai_pauses table ai did not
// make.
var errClash = errors.New("ai table: this database already has a table named ai_pauses that ai did not make: it lacks ai's columns. Rename that table, then run ai table again; nothing was written")

// Commands returns ai table, which writes the ai_pauses table's migration
// files into --dir, database/migrations by default.
func Commands() []velocity.Command {
	return []velocity.Command{{
		Group: "ai", Name: "table", Help: "Write the migration files of the ai_pauses table approvals need.",
		Flags: []velocity.Flag{{Name: "dir", Help: "The migrations folder.", Value: true, Default: "database/migrations"}},
		Run:   table,
	}}
}

// table writes the steps the folder lacks, unless the database has an
// ai_pauses table of its own.
func table(ctx context.Context, app *velocity.App, in velocity.Input) error {
	// Refuse an ai_pauses table of the app's own.
	if app.DB != nil {
		if err := checkClash(ctx, app.DB); err != nil {
			return err
		}
	}

	// Write the steps the folder lacks.
	wrote, err := tablefile.Write(in.String("dir"), "ai_pauses", steps)
	for _, name := range wrote {
		fmt.Fprintln(in.Out, "wrote", name)
	}

	if err == nil && len(wrote) == 0 {
		fmt.Fprintln(in.Out, "the ai_pauses table's migration files are all there")
	}

	return err
}

// pauseColumns reads every column of the ai_pauses table, and none of its
// rows.
const pauseColumns = `SELECT id, agent, owner, state, body, expires_at, created_at, claimed_at FROM ai_pauses WHERE 1 = 0`

// checkClash fails when d has an ai_pauses table without ai's columns.
func checkClash(ctx context.Context, d *db.DB) error {
	if _, err := db.Exec(ctx, d, `SELECT 1 FROM ai_pauses WHERE 1 = 0`); err != nil {
		return nil
	}

	if _, err := db.Exec(ctx, d, pauseColumns); err != nil {
		return errClash
	}

	return nil
}
