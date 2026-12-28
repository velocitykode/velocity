<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/logo-dark.svg">
    <img src=".github/assets/logo-light.svg" alt="Velocity" width="320">
  </picture>
</p>

Velocity is a web framework for Go: routing, database, sessions, sign in,
queues, mail, files, live updates and more, in one binary.

It needs Go 1.27 or later. The API still changes.

## Install

```
go get go.vel.build/velocity@main
```

## A small app

```go
package main

import (
	"context"
	"errors"
	"net/http"

	"go.vel.build/velocity"
	_ "go.vel.build/velocity/cache/memory"
	_ "go.vel.build/velocity/storage/local"
	"go.vel.build/velocity/web"
)

func main() { velocity.Exit(run(context.Background())) }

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
```

`go run .` serves it on http://localhost:4000, and `go run . -h` lists the
commands. A larger app reads its settings from the environment with
`config.Load`.

## A handler

A handler returns an error instead of writing one. The router answers it once,
as `application/problem+json`, and logs it. The text of an unexpected error
stays in the log.

This one checks the body, saves the user and queues a mail:

```go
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
```

The app says what the job does, and opens the queue when it serves. Call `setup`
after `velocity.New`:

```go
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
```

It needs a database with two tables:

1. Add a field `DBURL config.Secret` to the config, such as `sqlite://app.db`,
   and import the driver, `go.vel.build/velocity/db/sqlite`.
2. Write the users table in a migration file,
   `database/migrations/20260101000000_users.sql`:

   ```sql
   CREATE TABLE users (
   	id    INTEGER PRIMARY KEY,
   	email TEXT NOT NULL UNIQUE,
   	name  TEXT NOT NULL
   );
   ```
3. `go run . queue table` writes the migration files of the queue's own table.
4. `go run . db migrate` makes both tables.

## One package alone

Many packages work without the app. This one uses only the cache:

```go
cfg := cache.DefaultConfig()
cfg.Driver = "memory"
c, err := cache.New(ctx, cfg)
if err != nil {
	return err
}
defer c.Close()

reports := c.Space("reports")
if err := reports.Set(ctx, "daily", []byte("42 orders"), 10*time.Minute); err != nil {
	return err
}
data, found, err := reports.Get(ctx, "daily")
```

## Drivers

The core links no driver. An app imports the ones it uses, and a setting such
as `CacheDriver` picks one by name.

| Package | Drivers |
|---|---|
| `db` | `db/postgres`, `db/sqlite` |
| `cache` | `cache/memory`, `cache/redis` |
| `queue` | the app's database, `queue/memory`, `queue/redis` |
| `session` | `session/cookie`, `session/file` |
| `storage` | `storage/local`, `storage/memory`, `storage/s3` |
| `mail` | `mail/smtp`, `mail/log`, `mail/memory` |

`db/postgres`, `db/sqlite` and `storage/s3` use code from outside, so each is a
module of its own:

```
go get go.vel.build/velocity/db/sqlite@main
```

## Test an app

`webtest` sends requests to the app inside a test, without a server:

```go
c := webtest.New(t, app.Web)

var user User
c.PostJSON("/users", NewUser{Email: "ada@example.com", Name: "Ada"}).Status(201).JSON(&user)
c.PostJSON("/users", NewUser{Email: "ada@example.com", Name: "Ada"}).Problem(409)
c.PostJSON("/users", NewUser{Name: "Ada"}).Problem(422).Field("email")
```

## Docs

`go doc go.vel.build/velocity` explains the app and its settings. Every
exported name has a doc comment, and most packages have examples in
`example_test.go`.

## Tests of Velocity itself

```
go test -race ./...
(cd db/sqlite && go test -race ./...)
(cd storage/s3 && go test -race ./...)
(cd db/postgres && POSTGRES_TEST_URL=postgres://localhost:5432/postgres go test -race ./...)
```

Tests that need a Redis server are skipped without one. This starts two test
servers, which keep their files in a new folder, and sets the variables the
tests read:

```
export $(.github/redis.sh "$(mktemp -d)")
```

## Security

Please report a hole privately: see [SECURITY.md](SECURITY.md).

## License

[MIT](LICENSE)
