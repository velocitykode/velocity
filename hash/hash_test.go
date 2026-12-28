package hash_test

import (
	"errors"
	"strings"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/hash"
)

// python is "correct horse" at 1000 iterations with salt bytes 0..15, made
// by Python's hashlib.pbkdf2_hmac, an implementation apart from Go's.
const python = "$pbkdf2-sha512$i=1000$AAECAwQFBgcICQoLDA0ODw$Xpx07WjVx4vCIvrmBRj8uOoVVtGqJqtUv2J5bhizSQs"

// hasher returns a Hasher at n iterations.
func hasher(t testing.TB, n int) *hash.Hasher {
	t.Helper()
	h, err := hash.New(hash.Config{Iterations: n})
	if err != nil {
		t.Fatal(err)
	}

	return h
}

// TestDefaultConfig checks the default is the OWASP figure and New takes it.
func TestDefaultConfig(t *testing.T) {
	cfg := hash.DefaultConfig()
	if cfg.Iterations != 220_000 {
		t.Fatalf("Iterations = %d, want 220000", cfg.Iterations)
	}

	if _, err := hash.New(cfg); err != nil {
		t.Fatal(err)
	}
}

// TestNewRefuses checks New refuses counts out of range with a SettingError.
func TestNewRefuses(t *testing.T) {
	tests := []struct {
		n    int
		want string
	}{
		{0, "hash: Iterations=0 must be above zero"},
		{-1, "hash: Iterations=-1 must be above zero"},
		{hash.MaxIterations + 1, "hash: Iterations=10000001 must be at most 10000000"},
	}
	for _, tt := range tests {
		_, err := hash.New(hash.Config{Iterations: tt.n})
		if err == nil || err.Error() != tt.want {
			t.Fatalf("New(%d) = %v, want %q", tt.n, err, tt.want)
		}

		if e, ok := errors.AsType[*config.SettingError](err); !ok || e.Field != "Iterations" {
			t.Fatalf("New(%d) = %T, want a SettingError on Iterations", tt.n, err)
		}
	}
}

// TestMakeCheck checks a made hash matches its password only.
func TestMakeCheck(t *testing.T) {
	h := hasher(t, 1000)
	stored, err := h.Make("correct horse")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(stored, "$pbkdf2-sha512$i=1000$") {
		t.Fatalf("stored = %q", stored)
	}

	if err := h.Check("correct horse", stored); err != nil {
		t.Fatalf("Check right = %v", err)
	}

	if err := h.Check("correct horsE", stored); !errors.Is(err, hash.ErrMismatch) {
		t.Fatalf("Check wrong = %v, want ErrMismatch", err)
	}

	if h.NeedsRehash(stored) {
		t.Fatal("NeedsRehash on a fresh hash")
	}
}

// TestSalt checks two hashes of one password differ.
func TestSalt(t *testing.T) {
	h := hasher(t, 1)
	a, _ := h.Make("pw")
	b, _ := h.Make("pw")
	if a == b {
		t.Fatal("two hashes are equal")
	}
}

// TestPython checks Check reads a hash made by another implementation.
func TestPython(t *testing.T) {
	h := hasher(t, 1000)
	if err := h.Check("correct horse", python); err != nil {
		t.Fatal(err)
	}

	if err := h.Check("correct horse ", python); !errors.Is(err, hash.ErrMismatch) {
		t.Fatalf("Check wrong = %v", err)
	}
}

// TestRaiseCost checks an old hash still checks after the cost is raised,
// and is found for redoing.
func TestRaiseCost(t *testing.T) {
	old, _ := hasher(t, 1000).Make("pw")
	h := hasher(t, 2000)
	if err := h.Check("pw", old); err != nil {
		t.Fatal(err)
	}

	if !h.NeedsRehash(old) {
		t.Fatal("NeedsRehash = false on an older count")
	}

	// The python hash has the current count and sizes.
	if hasher(t, 1000).NeedsRehash(python) {
		t.Fatal("NeedsRehash = true on a current hash")
	}
}

// TestNeedsRehash checks other sizes, algorithms and junk need a rehash.
func TestNeedsRehash(t *testing.T) {
	h := hasher(t, 1000)
	for _, s := range []string{
		"",
		"junk",
		"$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA",
		"$pbkdf2-sha512$i=1000$AAECAwQFBgc$Xpx07WjVx4vCIvrmBRj8uOoVVtGqJqtUv2J5bhizSQs", // 8-byte salt
		"$pbkdf2-sha512$i=1000$AAECAwQFBgcICQoLDA0ODw$Xpx07WjVx4vCIvrmBRj8uA",           // 16-byte hash
	} {
		if !h.NeedsRehash(s) {
			t.Fatalf("NeedsRehash(%q) = false", s)
		}
	}
}

// TestPasswordLength checks Make refuses empty and oversized passwords,
// Check refuses oversized ones, and the longest one works.
func TestPasswordLength(t *testing.T) {
	h := hasher(t, 1)
	if _, err := h.Make(""); !errors.Is(err, hash.ErrEmpty) {
		t.Fatalf("Make empty = %v", err)
	}

	long := strings.Repeat("a", hash.MaxPassword+1)
	if _, err := h.Make(long); !errors.Is(err, hash.ErrTooLong) {
		t.Fatalf("Make long = %v", err)
	}

	if err := h.Check(long, python); !errors.Is(err, hash.ErrTooLong) {
		t.Fatalf("Check long = %v", err)
	}

	// The longest password is taken whole, not cut short.
	longest := long[:hash.MaxPassword]
	stored, err := h.Make(longest)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Check(longest, stored); err != nil {
		t.Fatal(err)
	}

	if err := h.Check(longest[:len(longest)-1], stored); !errors.Is(err, hash.ErrMismatch) {
		t.Fatalf("Check shorter = %v", err)
	}
}

// TestUnknownUser checks an empty stored string fails as a mismatch.
func TestUnknownUser(t *testing.T) {
	if err := hasher(t, 1).Check("pw", ""); !errors.Is(err, hash.ErrMismatch) {
		t.Fatalf("Check empty stored = %v", err)
	}
}

// TestMalformed checks Check refuses stored strings Make would not write.
func TestMalformed(t *testing.T) {
	const salt, sum = "AAECAwQFBgcICQoLDA0ODw", "Xpx07WjVx4vCIvrmBRj8uOoVVtGqJqtUv2J5bhizSQs"
	format := []string{
		"x",
		"pbkdf2-sha512$i=1000$" + salt + "$" + sum,
		"$",
		"$PBKDF2$i=1000$" + salt + "$" + sum,
		"$" + strings.Repeat("a", 33) + "$x",
		"$pbkdf2-sha512",
		"$pbkdf2-sha512$i=1000$" + salt,
		"$pbkdf2-sha512$i=1000$" + salt + "$" + sum + "$",
		"$pbkdf2-sha512$n=1000$" + salt + "$" + sum,
		"$pbkdf2-sha512$i=$" + salt + "$" + sum,
		"$pbkdf2-sha512$i=01000$" + salt + "$" + sum,
		"$pbkdf2-sha512$i=+1000$" + salt + "$" + sum,
		"$pbkdf2-sha512$i=10a0$" + salt + "$" + sum,
		"$pbkdf2-sha512$i=0$" + salt + "$" + sum,
		"$pbkdf2-sha512$i=10000001$" + salt + "$" + sum,
		"$pbkdf2-sha512$i=999999999$" + salt + "$" + sum,
		"$pbkdf2-sha512$i=1000$" + salt + "==$" + sum,
		"$pbkdf2-sha512$i=1000$AAECAwQFBg$" + sum,                       // 7-byte salt
		"$pbkdf2-sha512$i=1000$AAECAwQFBgcICQoLDA0ODx$" + sum,           // trailing bits
		"$pbkdf2-sha512$i=1000$" + salt + "$" + sum[:20],                // 15-byte hash
		"$pbkdf2-sha512$i=1000$" + strings.Repeat("A", 87) + "$" + sum,  // 65-byte salt
		"$pbkdf2-sha512$i=1000$" + salt + "$" + strings.Repeat("A", 87), // 65-byte hash
		"$pbkdf2-sha512$i=1000$" + salt[:10] + "\n" + salt[10:] + "$" + sum,
		"$pbkdf2-sha512$i=1000$" + salt + "$" + sum + strings.Repeat("A", 200),
	}
	h := hasher(t, 1000)
	for _, s := range format {
		if err := h.Check("correct horse", s); !errors.Is(err, hash.ErrFormat) {
			t.Fatalf("Check(%q) = %v, want ErrFormat", s, err)
		}
	}

	// Well-formed strings of other algorithms are told apart.
	for _, s := range []string{
		"$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA",
		"$2y$10$abcdefghijklmnopqrstuu5Wd1qRIbW7Lx6yqC7Gz0rZ1nS8wGq",
		"$pbkdf2-sha256$i=600000$" + salt + "$" + sum,
	} {
		if err := h.Check("pw", s); !errors.Is(err, hash.ErrAlgorithm) {
			t.Fatalf("Check(%q) = %v, want ErrAlgorithm", s, err)
		}
	}
}
