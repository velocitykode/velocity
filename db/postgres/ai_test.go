package postgres_test

import (
	"testing"

	"go.vel.build/velocity/internal/aitest"
)

// TestApprovals runs the ai approval suite on a schema of its own on the
// test server.
func TestApprovals(t *testing.T) {
	aitest.Approvals(t, func(t *testing.T) string { return schema(t, serverURL(t)) })
}
