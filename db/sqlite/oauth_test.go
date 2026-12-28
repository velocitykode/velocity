package sqlite_test

import (
	"path/filepath"
	"testing"

	"go.vel.build/velocity/internal/oauthtest"
)

// TestOAuthIssuer runs the oauth Issuer suite on SQLite files.
func TestOAuthIssuer(t *testing.T) {
	oauthtest.Run(t, func(t testing.TB) string {
		return "sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "test.db"))
	})
}
