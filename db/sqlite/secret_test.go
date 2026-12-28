package sqlite_test

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/secrettest"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/queue"
)

// secretJob fails with the value of its name, by a panic or an error.
type secretJob struct {
	Name  string
	Panic bool
}

// JobName names it.
func (secretJob) JobName() string { return "secret" }

// jobsTable returns the migration files that queue table writes.
func jobsTable(t *testing.T) fs.FS {
	t.Helper()
	dir := t.TempDir()
	app := apptest.New(t, nil, apptest.Fields("Queue", queue.DefaultConfig()))
	app.Commands(queue.Commands(func(*queue.Workers, *db.DB) {})...)
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = []string{"app", "queue", "table", "--dir", dir}
	if err := app.Run(t.Context()); err != nil {
		t.Fatal(err)
	}

	return os.DirFS(dir)
}

// TestSecretInJob checks that a job that fails with a config.Secret shows its
// text neither in the log, nor in its error, nor in the table of jobs.
func TestSecretInJob(t *testing.T) {
	// Open a queue on a new database.
	var logs bytes.Buffer
	l, err := log.NewWriter(log.Config{Format: "text", Level: "debug"}, &logs)
	if err != nil {
		t.Fatal(err)
	}
	url := map[string]any{"DBURL": config.NewSecret("sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "app.db")))}
	app := apptest.New(t, l, url, apptest.Fields("Queue", queue.DefaultConfig()))
	if _, err := db.Migrate(t.Context(), app.DB, jobsTable(t)); err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })

	// Fail a job with each value, both ways, on its last try.
	values := secrettest.Values()
	queue.Handle(q.Workers(), func(_ context.Context, j secretJob) error {
		if j.Panic {
			panic(values[j.Name])
		}

		return fmt.Errorf("start: %+v", values[j.Name])
	}, queue.Tries(1))
	for name := range values {
		for _, p := range []bool{true, false} {
			if err := q.Push(t.Context(), nil, secretJob{name, p}); err != nil {
				t.Fatal(err)
			}
		}
	}
	n, failed := q.Workers().Work(t.Context(), nil)
	if n != 2*len(values) || failed == nil {
		t.Fatalf("Work = %d, %v, want %d failed jobs", n, failed, 2*len(values))
	}

	// Read what the table keeps.
	type row struct {
		Payload string `db:"payload"`
		Error   string `db:"last_error"`
	}
	rows, err := db.Query[row](t.Context(), app.DB, `SELECT payload, last_error FROM jobs WHERE state = 'failed'`)
	if err != nil || len(rows) != n {
		t.Fatalf("%d failed rows, %v, want %d", len(rows), err, n)
	}
	for _, r := range rows {
		if r.Error == "" || secrettest.Shows(r.Error) {
			t.Errorf("%s: last_error = %q", r.Payload, r.Error)
		}
	}
	if secrettest.Shows(logs.String()) || secrettest.Shows(failed.Error()) {
		t.Errorf("the log or the error shows the text")
	}
}
