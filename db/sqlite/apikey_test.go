package sqlite_test

import (
	"path/filepath"
	"testing"

	"go.vel.build/velocity/internal/apikeytest"
)

// TestAPIKey runs the auth/apikey suite on SQLite files.
func TestAPIKey(t *testing.T) {
	apikeytest.Run(t, func(t testing.TB) string {
		return "sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "test.db"))
	})
}

// BenchmarkAPIKey runs the key lookup benchmark on a SQLite file.
func BenchmarkAPIKey(b *testing.B) {
	apikeytest.Bench(b, func(t testing.TB) string {
		return "sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "test.db"))
	})
}
