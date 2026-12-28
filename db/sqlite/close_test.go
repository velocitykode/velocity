package sqlite_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	velocity "go.vel.build/velocity"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/dbhook"
	_ "go.vel.build/velocity/storage/local"
)

// TestCloseOrder checks that app.DB closes after the OnClose funcs, so a
// worker that stops at Close still runs its last query and logs it, and
// that a query after Close fails with ErrClosed.
func TestCloseOrder(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	logFile := filepath.Join(dir, "app.log")
	cfg := struct {
		LogStack      []string
		LogFile       string
		CacheDriver   string
		StorageDriver string
		StorageDir    string
		DBURL         config.Secret
	}{[]string{"file"}, logFile, "memory", "local", dir, config.NewSecret("sqlite://" + escape.Replace(filepath.Join(dir, "app.db")))}
	app, err := velocity.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	// The last query runs and logs as the app closes.
	app.OnClose(func() error {
		n, err := db.Query[int64](context.Background(), app.DB, `SELECT 41 + 1`)
		if err != nil {
			return err
		}

		app.Log.Info(context.Background(), "last query", "n", n[0])

		return nil
	})

	if err := app.Close(); err != nil {
		t.Fatal(err)
	}

	logs, err := os.ReadFile(logFile)
	if err != nil || !strings.Contains(string(logs), `msg="last query" n=42`) {
		t.Fatalf("log %q, %v", logs, err)
	}

	if _, err := db.Query[int64](ctx, app.DB, `SELECT 1`); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("query after Close = %v", err)
	}
}

// TestBeginCanceled checks that dbtest's begin on an open pool fails with
// the context's error.
func TestBeginCanceled(t *testing.T) {
	d, err := dbOpen(t.Context(), "sqlite://:memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	begin := dbhook.Begin.(func(context.Context, *db.DB) (*db.Tx, func() error, error))
	if _, _, err := begin(ctx, d); !errors.Is(err, context.Canceled) {
		t.Fatalf("begin = %v, want context.Canceled", err)
	}
}
