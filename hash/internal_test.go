package hash

import (
	"errors"
	"testing"
)

// errKey is the error the failing key returns.
var errKey = errors.New("key failed")

// failing returns a Hasher whose key derivation fails, as PBKDF2 can in
// FIPS 140-3 only mode.
func failing(t *testing.T) *Hasher {
	t.Helper()
	h, err := New(Config{Iterations: 1})
	if err != nil {
		t.Fatal(err)
	}

	h.key = func(string, []byte, int, int) ([]byte, error) { return nil, errKey }

	return h
}

// TestKeyFails checks Make and Check pass on a derivation error.
func TestKeyFails(t *testing.T) {
	h := failing(t)
	if _, err := h.Make("pw"); !errors.Is(err, errKey) || err.Error() != "hash: key failed" {
		t.Fatalf("Make = %v", err)
	}

	stored := format(1, make([]byte, saltSize), make([]byte, keySize))
	if err := h.Check("pw", stored); !errors.Is(err, errKey) {
		t.Fatalf("Check = %v", err)
	}
}

// TestBlankCost checks Check with no stored string derives at the current
// count, so it costs what a real check costs.
func TestBlankCost(t *testing.T) {
	h, _ := New(Config{Iterations: 1234})
	var got int
	h.key = func(_ string, _ []byte, iter, n int) ([]byte, error) {
		got = iter

		return make([]byte, n), nil
	}

	if err := h.Check("pw", ""); !errors.Is(err, ErrMismatch) {
		t.Fatalf("Check = %v", err)
	}

	if got != 1234 {
		t.Fatalf("derived at %d, want 1234", got)
	}
}

// TestErrTooLongText checks that ErrTooLong names MaxPassword.
func TestErrTooLongText(t *testing.T) {
	if got := ErrTooLong.Error(); got != "hash: password is longer than 1024 bytes" {
		t.Errorf("ErrTooLong = %q", got)
	}
}
