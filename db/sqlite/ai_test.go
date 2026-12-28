package sqlite_test

import (
	"path/filepath"
	"testing"

	"go.vel.build/velocity/internal/aitest"
)

// TestApprovals runs the ai approval suite on a SQLite file.
func TestApprovals(t *testing.T) {
	aitest.Approvals(t, func(t *testing.T) string {
		return "sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "ai.db"))
	})
}
