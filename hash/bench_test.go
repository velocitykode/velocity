package hash_test

import (
	"testing"

	"go.vel.build/velocity/hash"
)

// BenchmarkMake measures Make at the default count.
func BenchmarkMake(b *testing.B) {
	h := hasher(b, hash.DefaultIterations)
	for b.Loop() {
		if _, err := h.Make("correct horse battery staple"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCheck measures Check of a right password at the default count.
func BenchmarkCheck(b *testing.B) {
	h := hasher(b, hash.DefaultIterations)
	stored, err := h.Make("correct horse battery staple")
	if err != nil {
		b.Fatal(err)
	}

	for b.Loop() {
		if err := h.Check("correct horse battery staple", stored); err != nil {
			b.Fatal(err)
		}
	}
}
