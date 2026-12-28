package crypt_test

import (
	"testing"

	"go.vel.build/velocity/crypt"
)

// sizes are the plain lengths the benchmarks use.
var sizes = []struct {
	name string
	n    int
}{
	{"small", 64},
	{"max", maxPlain},
}

// BenchmarkEncrypt measures Encrypt of a small and of the longest plain.
func BenchmarkEncrypt(b *testing.B) {
	k := keyring(b, crypt.Config{Key: key(1)})
	for _, s := range sizes {
		b.Run(s.name, func(b *testing.B) {
			plain := make([]byte, s.n)
			b.SetBytes(int64(s.n))
			for b.Loop() {
				if _, err := k.Encrypt("cookie:session", plain); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkDecrypt measures Decrypt of a small and of the longest text.
func BenchmarkDecrypt(b *testing.B) {
	k := keyring(b, crypt.Config{Key: key(1)})
	for _, s := range sizes {
		b.Run(s.name, func(b *testing.B) {
			text := encrypt(b, k, "cookie:session", make([]byte, s.n))
			b.SetBytes(int64(s.n))
			for b.Loop() {
				if _, err := k.Decrypt("cookie:session", text); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
