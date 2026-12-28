package postgres_test

import (
	"testing"

	"go.vel.build/velocity/internal/tabletest"
)

// TestEmptyDatabase runs the suite of every package with an Open on an empty
// schema of the test server.
func TestEmptyDatabase(t *testing.T) {
	url := serverURL(t)
	tabletest.Run(t, func(t testing.TB) string { return schema(t, url) })
}
