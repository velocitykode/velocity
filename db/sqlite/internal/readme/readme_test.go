// Package readme_test holds the Go code of the README and runs it. It is in
// this module because the code needs a database driver.
package readme_test

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity"
	"go.vel.build/velocity/cache"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	_ "go.vel.build/velocity/db/sqlite"
	"go.vel.build/velocity/queue"
	_ "go.vel.build/velocity/storage/local"
	"go.vel.build/velocity/validate"
	"go.vel.build/velocity/web"
	"go.vel.build/velocity/webtest"
)

// From here to setup the code is the README's, word for word: TestWords
// checks that.

func run(ctx context.Context) (err error) {
	// Start the core services. Each driver is one the app imports.
	app, err := velocity.New(ctx, struct{ CacheDriver, StorageDriver string }{"memory", "local"})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, app.Close()) }()

	app.Web.Handle("GET /{$}", func(w http.ResponseWriter, r *http.Request) error {
		return web.JSON(w, map[string]string{"hello": "world"})
	})

	// Serve on port 4000, or run the command the arguments name.
	return app.Run(ctx)
}

// NewUser is the body of POST /users.
type NewUser struct {
	Email string `json:"email"`
	Name  string `json:"name"`
}

// Validate runs when the body is read. An error lists each bad field.
func (in NewUser) Validate() error {
	var errs validate.Errors
	errs.Check("email", validate.Required(in.Email), validate.Email(in.Email))
	errs.Check("name", validate.Required(in.Name), validate.MaxLen(in.Name, 100))

	return errs.Err()
}

// User is a row of the users table.
type User struct {
	ID    int64  `db:"id" json:"id"`
	Email string `db:"email" json:"email"`
	Name  string `db:"name" json:"name"`
}

// Welcome is the job that sends the first mail.
type Welcome struct {
	UserID int64 `json:"user_id"`
}

func (Welcome) JobName() string { return "welcome" }

func createUser(app *velocity.App, q *queue.Queue) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		var in NewUser
		if err := validate.JSON(w, r, &in); err != nil {
			return err // 422 with the bad fields
		}

		// Save the user and the job together, or neither.
		var user User
		err := app.DB.Tx(r.Context(), func(tx *db.Tx) error {
			rows, err := db.Query[User](r.Context(), tx, `INSERT INTO users (email, name) VALUES ($1, $2) RETURNING id, email, name`, in.Email, in.Name)
			if err != nil {
				return err // 409 when the email is taken
			}
			user = rows[0]

			return q.Push(r.Context(), tx, Welcome{UserID: user.ID})
		})
		if err != nil {
			return err
		}

		return web.JSONStatus(w, http.StatusCreated, user)
	}
}

// jobs says what each job does.
func jobs(w *queue.Workers, d *db.DB) {
	queue.Handle(w, func(ctx context.Context, job Welcome) error {
		return sendWelcome(ctx, d, job.UserID)
	})
}

func setup(app *velocity.App) {
	// Add queue table, queue work and the other queue commands.
	app.Commands(queue.Commands(jobs)...)

	// When the app serves, open the queue, start its workers and add the route.
	app.OnServe(func(ctx context.Context) error {
		q, err := queue.Open(ctx, app)
		if err != nil {
			return err
		}
		app.OnClose(q.Close)

		w := q.Workers()
		jobs(w, app.DB)
		w.Start(ctx)

		app.Web.Handle("POST /users", createUser(app, q))

		return nil
	})
}

// sendWelcome is the app's own code; a test sets it.
var sendWelcome func(ctx context.Context, d *db.DB, user int64) error

// report is the README's use of the cache alone.
func report(ctx context.Context) (string, bool, error) {
	cfg := cache.DefaultConfig()
	cfg.Driver = "memory"
	c, err := cache.New(ctx, cfg)
	if err != nil {
		return "", false, err
	}
	defer c.Close()

	reports := c.Space("reports")
	if err := reports.Set(ctx, "daily", []byte("42 orders"), 10*time.Minute); err != nil {
		return "", false, err
	}
	data, found, err := reports.Get(ctx, "daily")

	return string(data), found, err
}

// TestApp runs the small app's command list; the server itself needs a port.
func TestApp(t *testing.T) {
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	os.Args = []string{"app", "-h"}
	if err := run(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// TestUsers sends the README's requests to its handler, on a real database
// with the queue's own table.
func TestUsers(t *testing.T) {
	// The migration file is the README's.
	text, err := os.ReadFile("../../../../README.md")
	if err != nil {
		t.Fatal(err)
	}

	sql := regexp.MustCompile("(?s)```sql\n(.*?)```").FindSubmatch(text)
	if sql == nil {
		t.Fatal("the README has no users table")
	}

	t.Chdir(t.TempDir())
	if err := os.MkdirAll("database/migrations", 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile("database/migrations/20260101000000_users.sql", sql[1], 0o600); err != nil {
		t.Fatal(err)
	}

	// Each command runs on an app of its own, as in a terminal.
	open := func() *velocity.App {
		app, err := velocity.New(t.Context(), struct {
			CacheDriver, StorageDriver, WebAddr string
			DBURL                               config.Secret
		}{"memory", "local", "127.0.0.1:0", config.NewSecret("sqlite://app.db")})
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { app.Close() })
		setup(app)

		return app
	}

	args := os.Args
	t.Cleanup(func() { os.Args = args })
	for _, a := range [][]string{{"app", "queue", "table"}, {"app", "db", "migrate"}} {
		os.Args = a
		if err := open().Run(t.Context()); err != nil {
			t.Fatalf("%v: %v", a, err)
		}
	}

	// Serve the app, and go on once its setup has run.
	sent := make(chan int64, 1)
	sendWelcome = func(_ context.Context, _ *db.DB, user int64) error {
		sent <- user

		return nil
	}

	app, ready, ended := open(), make(chan struct{}), make(chan error, 1)
	app.OnServe(func(context.Context) error {
		close(ready)

		return nil
	})
	ctx, stop := context.WithCancel(t.Context())
	go func() { ended <- app.Serve(ctx) }()
	select {
	case <-ready:
	case err := <-ended:
		t.Fatalf("the app did not start: %v", err)
	}

	c := webtest.New(t, app.Web)

	var user User
	c.PostJSON("/users", NewUser{Email: "ada@example.com", Name: "Ada"}).Status(201).JSON(&user)
	c.PostJSON("/users", NewUser{Email: "ada@example.com", Name: "Ada"}).Problem(409)
	c.PostJSON("/users", NewUser{Name: "Ada"}).Problem(422).Field("email")

	// The job of the saved user runs.
	select {
	case id := <-sent:
		if id != user.ID || user.Email != "ada@example.com" {
			t.Fatalf("mail to %d, user %+v", id, user)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the job did not run")
	}

	stop()
	if err := <-ended; err != nil {
		t.Fatalf("Serve = %v", err)
	}
}

// TestCacheAlone reads back what the README's report wrote.
func TestCacheAlone(t *testing.T) {
	if data, found, err := report(t.Context()); data != "42 orders" || !found || err != nil {
		t.Fatalf("report = %q %v %v", data, found, err)
	}
}

// TestWords checks that each Go block of the README is in this file, so the
// two cannot drift apart. It leaves out what a test cannot hold: the package
// line, the imports, main, and a return that has more values here.
func TestWords(t *testing.T) {
	text, err := os.ReadFile("../../../../README.md")
	if err != nil {
		t.Fatal(err)
	}

	here, err := os.ReadFile("readme_test.go")
	if err != nil {
		t.Fatal(err)
	}

	// words returns the lines without indentation and the parts left out.
	head := regexp.MustCompile(`(?s)package main.*?\n\)\n|func main\(\).*?\n`)
	words := func(s string) []string {
		var out []string
		for l := range strings.Lines(head.ReplaceAllString(s, "")) {
			l = strings.Replace(strings.TrimSpace(l), `return "", false, err`, "return err", 1)
			if l != "" {
				out = append(out, l)
			}
		}

		return out
	}

	mine := words(string(here))
	blocks := regexp.MustCompile("(?s)```go\n(.*?)```").FindAllStringSubmatch(string(text), -1)
	if len(blocks) != 5 {
		t.Fatalf("the README has %d Go blocks, want 5", len(blocks))
	}

	for _, b := range blocks {
		want := words(b[1])
		if !slices.ContainsFunc(slices.Collect(starts(mine, len(want))), func(got []string) bool { return slices.Equal(got, want) }) {
			t.Errorf("this block is not in the test, word for word:\n%s", b[1])
		}
	}
}

// starts yields every run of n lines.
func starts(lines []string, n int) iter.Seq[[]string] {
	return func(yield func([]string) bool) {
		for i := 0; i+n <= len(lines); i++ {
			if !yield(lines[i : i+n]) {
				return
			}
		}
	}
}
