package sqlite_test

import (
	"path/filepath"
	"testing"

	"go.vel.build/velocity/internal/queuetest"
	_ "go.vel.build/velocity/queue/memory"
)

// TestQueue runs the queue suite on SQLite files.
func TestQueue(t *testing.T) {
	queuetest.Run(t, func(t testing.TB) string {
		return "sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "test.db"))
	})
}

// BenchmarkQueue runs the queue benchmarks on a SQLite file.
func BenchmarkQueue(b *testing.B) {
	queuetest.Bench(b, queuetest.BenchDB(func(t testing.TB) string {
		return "sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "test.db"))
	}))
}
