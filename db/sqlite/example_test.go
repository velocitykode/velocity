package sqlite_test

import (
	"context"
	"fmt"
	"time"

	velocity "go.vel.build/velocity"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	_ "go.vel.build/velocity/db/sqlite"
	_ "go.vel.build/velocity/storage/local"
)

// User is a row of the users table; its db tags name the columns.
type User struct {
	ID       int64      `db:"id"`
	Email    string     `db:"email"`
	JoinedAt time.Time  `db:"joined_at"`
	LastSeen *time.Time `db:"last_seen"`
}

// Config is the app's config: DBURL names its database.
type Config struct {
	CacheDriver   string
	StorageDriver string
	DBURL         config.Secret
}

// An app imports the driver, and app.DB is the SQLite database its DBURL
// names. It reads rows into its own struct. Query matches the columns by name,
// so they may come in any order and leave fields out.
func Example() {
	ctx := context.Background()
	app, err := velocity.New(ctx, Config{CacheDriver: "memory", StorageDriver: "local", DBURL: config.NewSecret("sqlite://:memory:")})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer app.Close()

	// app.DB connects on its first query; the app closes it.
	d := app.DB

	// Make the table and add two users in one transaction.
	err = d.Tx(ctx, func(tx *db.Tx) error {
		if _, err := db.Exec(ctx, tx, `CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE, joined_at TIMESTAMP NOT NULL, last_seen TIMESTAMP)`); err != nil {
			return err
		}

		joined := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
		_, err := db.Exec(ctx, tx, `INSERT INTO users (id, email, joined_at) VALUES ($1, $2, $3), ($4, $5, $3)`, 1, "ada@example.com", joined, 2, "lin@example.com")

		return err
	})
	if err != nil {
		fmt.Println(err)
		return
	}

	// Read them back, newest first.
	users, err := db.Query[User](ctx, d, `SELECT email, id, joined_at, last_seen FROM users ORDER BY id DESC`)
	if err != nil {
		fmt.Println(err)
		return
	}

	for _, u := range users {
		fmt.Println(u.ID, u.Email, u.JoinedAt.Format(time.DateOnly), u.LastSeen)
	}
	// Output:
	// 2 lin@example.com 2026-12-25 <nil>
	// 1 ada@example.com 2026-12-25 <nil>
}
