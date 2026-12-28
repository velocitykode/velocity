package postgres_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	_ "go.vel.build/velocity/db/postgres"
	"go.vel.build/velocity/internal/dbhook"
)

// urlEnv is the variable that holds the test server's URL. Without it, the
// tests that need a server are skipped.
const urlEnv = "POSTGRES_TEST_URL"

// serverURL returns the test server's URL, or skips t without one.
func serverURL(t testing.TB) string {
	t.Helper()

	url := os.Getenv(urlEnv)
	if url == "" {
		t.Skip(urlEnv + " is not set: this test needs a Postgres server")
	}

	return url
}

// each runs fn as the subtest postgres, on a new schema of its own on the
// test server, dropped when it ends.
func each(t *testing.T, fn func(t *testing.T, d *db.DB)) {
	t.Helper()

	t.Run("postgres", func(t *testing.T) {
		d, err := openCfg(t.Context(), withURL(schema(t, serverURL(t))))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		fn(t, d)
	})
}

// schema creates a new schema on the server url names, dropped when t ends,
// and returns a URL whose connections use it. The name is not SQL from
// outside, so it is joined here, past db's constant rule.
func schema(t testing.TB, url string) string {
	t.Helper()

	server, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}

	name := "test_" + strings.ToLower(rand.Text())
	if _, err := server.ExecContext(t.Context(), `CREATE SCHEMA `+name); err != nil {
		t.Fatal(errors.Join(err, server.Close()))
	}

	t.Cleanup(func() {
		_, err := server.ExecContext(context.WithoutCancel(t.Context()), `DROP SCHEMA `+name+` CASCADE`)
		if err := errors.Join(err, server.Close()); err != nil {
			t.Error(err)
		}
	})

	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}

	return url + sep + "search_path=" + name
}

// dbOpen opens url with the registered driver.
func dbOpen(ctx context.Context, url string) (*db.DB, error) {
	return openCfg(ctx, withURL(url))
}

// openCfg opens the database cfg names and checks it answers.
func openCfg(ctx context.Context, cfg db.Config) (*db.DB, error) {
	return dbhook.Open.(func(context.Context, db.Config) (*db.DB, error))(ctx, cfg)
}

// withURL returns db's default config with url.
func withURL(url string) db.Config {
	cfg := db.DefaultConfig()
	cfg.URL = config.NewSecret(url)

	return cfg
}
