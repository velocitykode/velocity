package postgres_test

import (
	"testing"

	"go.vel.build/velocity/internal/mcptest"
)

// TestMCPApprovals runs the mcp approvals suite on new schemas of the test
// server.
func TestMCPApprovals(t *testing.T) {
	url := serverURL(t)
	mcptest.Run(t, func(t testing.TB) string { return schema(t, url) })
}
