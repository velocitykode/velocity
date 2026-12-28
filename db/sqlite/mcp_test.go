package sqlite_test

import (
	"path/filepath"
	"testing"

	"go.vel.build/velocity/internal/mcptest"
)

// TestMCPApprovals runs the mcp approvals suite on SQLite files.
func TestMCPApprovals(t *testing.T) {
	mcptest.Run(t, func(t testing.TB) string {
		return "sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "test.db"))
	})
}
