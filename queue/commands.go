package queue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/tablefile"
)

// maxListed is the most failed jobs queue status lists.
const maxListed = 20

// Commands returns the queue commands work, status, retry, drop and table,
// for the store the app's Queue fields name; handle adds the app's handlers,
// which get app.DB, nil without a database. Each command opens the queue when
// it runs. queue work checks the tables of every package the app opened, as
// the server does, and does not start without one; it stops on SIGINT or
// SIGTERM, and with --once fails when a try failed. Its --queue takes the
// place of QueueQueues, and retry resets the tries of each job it sets due
// again.
func Commands(handle func(w *Workers, d *db.DB)) []velocity.Command {
	// with reads the settings, lets edit change them, opens the queue, runs
	// f on it and app.DB, then closes the queue.
	with := func(ctx context.Context, app *velocity.App, edit func(cfg *Config), f func(q *Queue, d *db.DB) error) error {
		cfg, err := settings(app)
		if err != nil {
			return err
		}

		edit(&cfg)
		q, err := open(ctx, app, cfg)
		if err != nil {
			return err
		}

		return errors.Join(f(q, app.DB), q.Close())
	}

	// same leaves the settings as the app's fields give them.
	same := func(*Config) {}

	return []velocity.Command{
		{
			Group: "queue", Name: "work", Help: "Run jobs until stopped.",
			Flags: []velocity.Flag{
				{Name: "once", Help: "Run the due jobs, then exit."},
				{Name: "queue", Help: "Only these queues, comma-separated, such as billing,default.", Value: true},
			},
			Run: func(ctx context.Context, app *velocity.App, in velocity.Input) error {
				queues := func(cfg *Config) {
					if v := in.String("queue"); v != "" {
						cfg.Queues = nil
						for name := range strings.SplitSeq(v, ",") {
							cfg.Queues = append(cfg.Queues, strings.TrimSpace(name))
						}
					}
				}

				// Its jobs may use any package the app opened, so it checks the
				// tables as the server does.
				if err := tablefile.CheckAll(ctx, app); err != nil {
					return err
				}

				return with(ctx, app, queues, func(q *Queue, d *db.DB) error { return work(ctx, q, d, handle, in) })
			},
		},
		{
			Group: "queue", Name: "status", Help: "Count jobs by queue, name and state; list the newest failed.",
			Run: func(ctx context.Context, app *velocity.App, in velocity.Input) error {
				return with(ctx, app, same, func(q *Queue, _ *db.DB) error { return status(ctx, q.store, in.Out) })
			},
		},
		{
			Group: "queue", Name: "retry", Help: "Run a failed job again, its tries reset.",
			Args: []velocity.Arg{{Name: "id", Help: "The failed job's id."}},
			Flags: []velocity.Flag{
				{Name: "all", Help: "Every failed job."},
				{Name: "name", Help: "Only jobs of this name, with --all.", Value: true},
			},
			Run: func(ctx context.Context, app *velocity.App, in velocity.Input) error {
				return with(ctx, app, same, func(q *Queue, _ *db.DB) error { return retryCmd(ctx, q.store, in) })
			},
		},
		{
			Group: "queue", Name: "drop", Help: "Delete a failed job.",
			Args: []velocity.Arg{{Name: "id", Help: "The failed job's id.", Required: true}},
			Run: func(ctx context.Context, app *velocity.App, in velocity.Input) error {
				return with(ctx, app, same, func(q *Queue, _ *db.DB) error { return drop(ctx, q.store, in) })
			},
		},
		{
			Group: "queue", Name: "table", Help: "Write the database driver's migration files.",
			Flags: []velocity.Flag{{Name: "dir", Help: "The migrations folder.", Value: true, Default: "database/migrations"}},
			Run: func(ctx context.Context, app *velocity.App, in velocity.Input) error {
				return table(ctx, app, in)
			},
		},
	}
}

// work runs q's workers until ctx ends, or with --once the due jobs.
func work(ctx context.Context, q *Queue, d *db.DB, handle func(w *Workers, d *db.DB), in velocity.Input) error {
	// Add the app's handlers.
	w := q.Workers()
	handle(w, d)

	// Run the due jobs once.
	if in.Bool("once") {
		n, err := w.Work(ctx, nil)
		fmt.Fprintf(in.Out, "jobs run: %d\n", n)

		return err
	}

	// Run until the signal; closing the queue drains.
	w.Start(ctx)
	<-ctx.Done()

	return nil
}

// status writes the counts by queue, name and state, then the newest
// failed jobs.
func status(ctx context.Context, s Store, out io.Writer) error {
	// Read the counts and the newest failed jobs.
	cs, err1 := s.Counts(ctx)
	failedJobs, err2 := s.Failed(ctx, maxListed)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}

	if len(cs) == 0 {
		fmt.Fprintln(out, "no jobs")
		return nil
	}

	// Write a line per queue and name, a column per state.
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "QUEUE\tNAME\tREADY\tRUNNING\tFAILED")
	for _, c := range cs {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\n", c.Queue, c.Name, c.Ready, c.Running, c.Failed)
	}

	tw.Flush()

	// List the newest failed jobs, their errors quoted so no text drives
	// the terminal.
	if len(failedJobs) == 0 {
		return nil
	}

	fmt.Fprintln(out, "\nfailed, newest first:")
	tw = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, f := range failedJobs {
		fmt.Fprintf(tw, "%d\t%s\t%s\t%d tries\t%q\n", f.ID, f.Queue, f.Name, f.Attempts, cutText(f.LastError, 200))
	}

	return tw.Flush()
}

// retryCmd sets the failed job in.Arg("id"), or with --all every failed
// job, ready again.
func retryCmd(ctx context.Context, s Store, in velocity.Input) error {
	// Take one id or --all, not both.
	all, arg := in.Bool("all"), in.Arg("id")
	if all == (arg != "") {
		return fmt.Errorf("%w: queue retry takes a job id or --all", velocity.ErrUsage)
	}

	id := int64(0)
	if !all {
		var err error
		if id, err = parseID(arg); err != nil {
			return err
		}
	}

	// Set them ready.
	n, err := s.Revive(ctx, id, in.String("name"))
	if err != nil {
		return err
	}

	if !all && n == 0 {
		return fmt.Errorf("queue: no failed job %d", id)
	}

	fmt.Fprintf(in.Out, "ready again: %d\n", n)

	return nil
}

// drop deletes the failed job in.Arg("id").
func drop(ctx context.Context, s Store, in velocity.Input) error {
	id, err := parseID(in.Arg("id"))
	if err != nil {
		return err
	}

	ok, err := s.Drop(ctx, id)
	if err != nil {
		return err
	}

	if !ok {
		return fmt.Errorf("queue: no failed job %d", id)
	}

	fmt.Fprintf(in.Out, "dropped job %d\n", id)

	return nil
}

// parseID returns s as a job id, or a usage error.
func parseID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id < 1 {
		return 0, fmt.Errorf("%w: queue: job id %q is not a number above zero", velocity.ErrUsage, s)
	}

	return id, nil
}

// table writes the missing migration files into --dir, for the database
// driver; with another it says so and writes nothing. When the app has a
// database, it first refuses one whose jobs table the queue did not make.
func table(ctx context.Context, app *velocity.App, in velocity.Input) error {
	cfg, err := settings(app)
	if err != nil {
		return err
	}

	if cfg.Driver != "database" {
		fmt.Fprintf(in.Out, "queue table: the jobs table is the database driver's; this app's queue driver is %s, so there is nothing to write\n", cfg.Driver)
		return nil
	}

	// Refuse a jobs table of the app's own.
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
		fmt.Fprintln(in.Out, "the jobs table's migration files are all there")
	}

	return err
}
