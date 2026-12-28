package crypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"errors"
	"hash"
	"testing"

	"go.vel.build/velocity/config"
)

// BenchmarkDerive measures the per-call key setup Encrypt and Decrypt do:
// HKDF, the AES key schedule and the GCM setup.
func BenchmarkDerive(b *testing.B) {
	k, err := New(Config{Key: config.NewSecret(NewKey())})
	if err != nil {
		b.Fatal(err)
	}

	for b.Loop() {
		if _, err := k.cur.aead("cookie:session"); err != nil {
			b.Fatal(err)
		}
	}
}

// TestCryptoErrors checks that a failure in a crypto step, which a 32-byte
// key never meets, fails New, Encrypt and Decrypt cleanly.
func TestCryptoErrors(t *testing.T) {
	boom := errors.New("boom")
	cfg := Config{Key: config.NewSecret(NewKey())}

	// A failed extract fails New with ErrKey.
	t.Cleanup(func() { extract, expand, newBlock = hkdf.Extract[hash.Hash], hkdf.Expand[hash.Hash], aes.NewCipher })
	extract = func(func() hash.Hash, []byte, []byte) ([]byte, error) { return nil, boom }
	if _, err := New(cfg); !errors.Is(err, ErrKey) {
		t.Fatalf("New = %v", err)
	}

	extract = hkdf.Extract[hash.Hash]

	// A failed expand or cipher fails Encrypt and Decrypt.
	k, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	msg, err := k.Encrypt("p", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}

	for _, fail := range []func(){
		func() { expand = func(func() hash.Hash, []byte, string, int) ([]byte, error) { return nil, boom } },
		func() { newBlock = func([]byte) (cipher.Block, error) { return nil, boom } },
	} {
		fail()
		if _, err := k.Encrypt("p", []byte("x")); !errors.Is(err, boom) {
			t.Errorf("Encrypt = %v", err)
		}

		if _, err := k.Decrypt("p", msg); err != ErrDecrypt {
			t.Errorf("Decrypt = %v", err)
		}

		expand, newBlock = hkdf.Expand[hash.Hash], aes.NewCipher
	}
}
