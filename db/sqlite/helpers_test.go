package sqlite_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	_ "go.vel.build/velocity/db/sqlite"
	"go.vel.build/velocity/internal/dbhook"
)

// escape writes a path for a sqlite:// URL: a test's folder can hold a #,
// as in name#01.
var escape = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

// each runs fn as the subtest sqlite, on a new file in the test's folder.
func each(t *testing.T, fn func(t *testing.T, d *db.DB)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		d, err := openCfg(t.Context(), withURL("sqlite://"+escape.Replace(filepath.Join(t.TempDir(), "test.db"))))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		fn(t, d)
	})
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
