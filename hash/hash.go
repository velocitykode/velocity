// Package hash stores passwords. New builds a Hasher; Make turns a password
// into a string to store, and Check tests a password against it:
//
//	h, err := hash.New(hash.DefaultConfig())
//	stored, err := h.Make(password)
//	err = h.Check(password, stored) // nil on a match
//
// The hash is PBKDF2-HMAC-SHA512 from crypto/pbkdf2, with a random 16-byte
// salt and a 32-byte output, written in the PHC string format
// (https://c2sp.org/phc-strings):
//
//	$pbkdf2-sha512$i=220000$<salt>$<hash>
//
// Each stored string names its algorithm and iteration count, so Check reads
// old strings after the cost is raised, and NeedsRehash finds them so they
// can be made again at the next login, when the password is at hand.
package hash

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.vel.build/velocity/config"
)

const (
	// DefaultIterations is the PBKDF2-HMAC-SHA512 count the OWASP Password
	// Storage Cheat Sheet recommends, section PBKDF2, read 2026-12-24:
	// https://cheatsheetseries.owasp.org/cheatsheets/Password_Storage_Cheat_Sheet.html
	DefaultIterations = 220_000

	// MaxIterations is the highest count New accepts and Check reads, so a
	// changed stored string cannot hold one Check for minutes.
	MaxIterations = 10_000_000

	// MaxPassword is the longest password, in bytes, that Make and Check take.
	// NIST SP 800-63B-4 and the OWASP Authentication Cheat Sheet ask for a
	// maximum of at least 64 characters, and a bound against denial of
	// service; this fits 64 characters of 4-byte UTF-8 four times over.
	MaxPassword = 1024
)

// The parts of a stored string.
const (
	// algorithm is the PHC id of the strings Make writes.
	algorithm = "pbkdf2-sha512"
	// saltSize is the salt length Make uses; c2sp.org/phc-strings suggests 16.
	saltSize = 16
	// keySize is the output length Make uses; c2sp.org/phc-strings suggests 32.
	keySize = 32
	// minSalt and maxSalt bound the salt length Check reads.
	minSalt, maxSalt = 8, 64
	// minKey and maxKey bound the output length Check reads; maxKey is one
	// SHA-512 output, so a stored string cannot ask for a second pass.
	minKey, maxKey = 16, 64
	// maxStored is longer than any string Check accepts.
	maxStored = 256
)

// b64 is the PHC encoding: standard base64, no padding, zero trailing bits.
var b64 = base64.RawStdEncoding.Strict()

// Errors Make and Check return.
var (
	// ErrMismatch is the error Check returns for a wrong password.
	ErrMismatch = errors.New("hash: password does not match")
	// ErrEmpty is the error Make returns for an empty password.
	ErrEmpty = errors.New("hash: password is empty")
	// ErrTooLong is the error Make and Check return for a password longer
	// than MaxPassword.
	ErrTooLong = fmt.Errorf("hash: password is longer than %d bytes", MaxPassword)
	// ErrFormat is the error Check returns for a stored string it cannot read.
	ErrFormat = errors.New("hash: stored hash is malformed")
	// ErrAlgorithm is the error Check returns for a well-formed stored string
	// of another algorithm, such as $argon2id$ or $2y$.
	ErrAlgorithm = errors.New("hash: stored hash uses an unknown algorithm")
)

// Config is the cost of a hash.
type Config struct {
	// Iterations is the PBKDF2 count; raise it as hardware gets faster.
	Iterations int
}

// DefaultConfig returns DefaultIterations.
func DefaultConfig() Config { return Config{Iterations: DefaultIterations} }

// Hasher makes and checks password hashes. Many goroutines can use one at
// once.
type Hasher struct {
	// iter is the count Make uses.
	iter int
	// key derives n bytes from a password; tests replace it.
	key func(password string, salt []byte, iter, n int) ([]byte, error)
}

// New checks cfg and returns a Hasher. It fails with a config.SettingError
// when Iterations is not between 1 and MaxIterations.
func New(cfg Config) (*Hasher, error) {
	// Refuse a count outside the range Check reads.
	if cfg.Iterations < 1 {
		return nil, config.Invalid("hash", "Iterations", cfg.Iterations, "must be above zero")
	}

	if cfg.Iterations > MaxIterations {
		return nil, config.Invalid("hash", "Iterations", cfg.Iterations, "must be at most "+strconv.Itoa(MaxIterations))
	}

	return &Hasher{iter: cfg.Iterations, key: derive}, nil
}

// derive is PBKDF2-HMAC-SHA512.
func derive(password string, salt []byte, iter, n int) ([]byte, error) {
	return pbkdf2.Key(sha512.New, password, salt, iter, n)
}

// Make returns the stored string for password, with a new random salt. It
// fails with ErrEmpty or ErrTooLong; it never cuts a password short.
func (h *Hasher) Make(password string) (string, error) {
	// Refuse an empty or oversized password.
	if password == "" {
		return "", ErrEmpty
	}

	if len(password) > MaxPassword {
		return "", ErrTooLong
	}

	// Derive the hash from a new salt.
	salt := make([]byte, saltSize)
	rand.Read(salt)
	sum, err := h.key(password, salt, h.iter, keySize)
	if err != nil {
		return "", fmt.Errorf("hash: %w", err)
	}

	return format(h.iter, salt, sum), nil
}

// format writes a stored string.
func format(iter int, salt, sum []byte) string {
	return "$" + algorithm + "$i=" + strconv.Itoa(iter) + "$" + b64.EncodeToString(salt) + "$" + b64.EncodeToString(sum)
}

// blank is the salt Check derives with when there is no stored string.
var blank = make([]byte, saltSize)

// Check returns nil when password matches stored, comparing in constant
// time. It fails with ErrMismatch, ErrTooLong, ErrFormat or ErrAlgorithm;
// treat any error as a failed login. An empty stored, as for an unknown
// user, costs the time of a real check and fails with ErrMismatch, so it
// takes as long as a wrong password for a hash at the current count. A
// hash at an older count checks faster until NeedsRehash has it redone.
func (h *Hasher) Check(password, stored string) error {
	// Refuse an oversized password: Make never stores one.
	if len(password) > MaxPassword {
		return ErrTooLong
	}

	// With no stored string, spend the time of a check and fail.
	if stored == "" {
		_, _ = h.key(password, blank, h.iter, keySize)

		return ErrMismatch
	}

	// Read the stored string.
	p, err := parse(stored)
	if err != nil {
		return err
	}

	// Derive with its settings and compare in constant time.
	sum, err := h.key(password, p.salt, p.iter, len(p.sum))
	if err != nil {
		return fmt.Errorf("hash: %w", err)
	}

	if subtle.ConstantTimeCompare(sum, p.sum) != 1 {
		return ErrMismatch
	}

	return nil
}

// NeedsRehash reports whether stored differs from what Make writes now: an
// older count, another algorithm or size, or a string Check cannot read.
// Call it after a Check that passed, and store Make's new string.
func (h *Hasher) NeedsRehash(stored string) bool {
	p, err := parse(stored)

	return err != nil || p.iter != h.iter || len(p.salt) != saltSize || len(p.sum) != keySize
}

// parsed is a stored string read by parse.
type parsed struct {
	iter      int
	salt, sum []byte
}

// parse reads a stored string, refusing any form Make would not write
// byte for byte at some count, salt and output length.
func parse(stored string) (parsed, error) {
	// Split $id$i=N$salt$hash; base64 skips line breaks, so refuse them.
	if len(stored) > maxStored || strings.ContainsAny(stored, "\r\n") {
		return parsed{}, ErrFormat
	}

	parts := strings.Split(stored, "$")
	if len(parts) < 2 || parts[0] != "" {
		return parsed{}, ErrFormat
	}

	// Tell another algorithm from junk.
	if parts[1] != algorithm {
		if validID(parts[1]) {
			return parsed{}, ErrAlgorithm
		}

		return parsed{}, ErrFormat
	}

	if len(parts) != 5 {
		return parsed{}, ErrFormat
	}

	// Read the count.
	digits, ok := strings.CutPrefix(parts[2], "i=")
	if !ok {
		return parsed{}, ErrFormat
	}

	iter, ok := parseCount(digits)
	if !ok {
		return parsed{}, ErrFormat
	}

	// Decode the salt and the hash, and check their lengths.
	salt, err := b64.DecodeString(parts[3])
	if err != nil || len(salt) < minSalt || len(salt) > maxSalt {
		return parsed{}, ErrFormat
	}

	sum, err := b64.DecodeString(parts[4])
	if err != nil || len(sum) < minKey || len(sum) > maxKey {
		return parsed{}, ErrFormat
	}

	return parsed{iter: iter, salt: salt, sum: sum}, nil
}

// parseCount reads a decimal count from 1 to MaxIterations with no sign or
// leading zero.
func parseCount(s string) (int, bool) {
	// Eight digits hold MaxIterations and cannot overflow.
	if s == "" || len(s) > 8 || s[0] == '0' {
		return 0, false
	}

	n := 0
	for _, c := range []byte(s) {
		if c < '0' || c > '9' {
			return 0, false
		}

		n = n*10 + int(c-'0')
	}

	return n, n <= MaxIterations
}

// validID reports whether id is a PHC id: 1 to 32 of a-z, 0-9 and -.
func validID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}

	for _, c := range []byte(id) {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}

	return true
}
