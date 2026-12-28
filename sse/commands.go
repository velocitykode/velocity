package sse

import (
	"context"
	"fmt"

	velocity "go.vel.build/velocity"
)

// Commands returns the sse command group: sse table writes the database
// driver's migration files into --dir.
func Commands() []velocity.Command {
	return []velocity.Command{{
		Group: "sse", Name: "table", Help: "Write the database driver's migration files.",
		Flags: []velocity.Flag{{Name: "dir", Help: "The migrations folder.", Value: true, Default: "database/migrations"}},
		Run:   table,
	}}
}

// table writes the sse_events table's migration files the folder lacks,
// unless the app's driver is not database or the database has an
// sse_events table of its own.
func table(ctx context.Context, app *velocity.App, in velocity.Input) error {
	cfg, err := settings(app)
	if err != nil {
		return err
	}

	if cfg.Driver != "database" {
		fmt.Fprintf(in.Out, "sse table: the sse_events table is the database driver's; this app's sse driver is %q, so there is nothing to write\n", cfg.Driver)
		return nil
	}

	// Refuse an sse_events table of the app's own.
	if app.DB != nil {
		if err := checkClash(ctx, app.DB); err != nil {
			return err
		}
	}

	// Write the steps the folder lacks.
	wrote, err := writeTable(in.String("dir"))
	for _, name := range wrote {
		fmt.Fprintln(in.Out, "wrote", name)
	}

	if err == nil && len(wrote) == 0 {
		fmt.Fprintln(in.Out, "the sse_events table's migration files are all there")
	}

	return err
}
