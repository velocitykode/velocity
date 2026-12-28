package postgres_test

import (
	"testing"

	"go.vel.build/velocity/internal/apikeytest"
)

// TestAPIKey runs the auth/apikey suite on new schemas of the test server.
func TestAPIKey(t *testing.T) {
	url := serverURL(t)
	apikeytest.Run(t, func(t testing.TB) string { return schema(t, url) })
}

// BenchmarkAPIKey runs the key lookup benchmark on a new schema of the test
// server.
func BenchmarkAPIKey(b *testing.B) {
	url := serverURL(b)
	apikeytest.Bench(b, func(t testing.TB) string { return schema(t, url) })
}
