package sqlite_test

import (
	"path/filepath"
	"testing"

	"go.vel.build/velocity/internal/tabletest"
)

// TestEmptyDatabase runs the suite of every package with an Open on an empty
// SQLite file.
func TestEmptyDatabase(t *testing.T) {
	tabletest.Run(t, func(t testing.TB) string {
		return "sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "test.db"))
	})
}
