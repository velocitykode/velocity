package postgres_test

import (
	"testing"

	"go.vel.build/velocity/internal/queuetest"
	_ "go.vel.build/velocity/queue/memory"
)

// TestQueue runs the queue suite on new schemas of the test server.
func TestQueue(t *testing.T) {
	url := serverURL(t)
	queuetest.Run(t, func(t testing.TB) string { return schema(t, url) })
}

// BenchmarkQueue runs the queue benchmarks on a new schema of the test
// server.
func BenchmarkQueue(b *testing.B) {
	url := serverURL(b)
	queuetest.Bench(b, queuetest.BenchDB(func(t testing.TB) string { return schema(t, url) }))
}
