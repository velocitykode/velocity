// Package crypt encrypts values an app keeps in places it does not control,
// such as cookies, links and database fields, so they stay secret and any
// change is caught. New builds a Keyring from the app key:
//
//	k, err := crypt.New(crypt.Config{Key: key})
//	text, err := k.Encrypt("cookie:session", data)
//	data, err := k.Decrypt("cookie:session", text)
//
// Each purpose gets its own key, derived from the app key with HKDF-SHA256
// (RFC 5869), so text made for one purpose never decrypts under another. The
// cipher is AES-256-GCM with a random nonce.
//
// The text is base64url without padding of:
//
//	version (1 byte) | key id (4 bytes) | nonce (12 bytes) | ciphertext | tag (16 bytes)
//
// The key id is the first 4 bytes of SHA-256 of the 32 key bytes. Decrypt
// refuses text whose version or key id is not the keyring's, so text made
// with any other key does not open. The version and key id are
// authenticated with the ciphertext.
package crypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"strings"
	"unicode"

	"go.vel.build/velocity/config"
)

// Config is the app key. The key is a Secret, so printing or logging a
// Config never shows it.
type Config struct {
	// Key is the base64 of 32 random bytes; it encrypts and decrypts.
	Key config.Secret
}

// DefaultConfig returns no key: an app makes its Key with NewKey.
func DefaultConfig() Config { return Config{} }

// ErrKey is the error for a key New cannot use, and for Encrypt on a Keyring
// New did not make or with an empty purpose. Decrypt returns ErrDecrypt for
// those.
var ErrKey = errors.New("crypt: bad key")

// badKey returns the setting error for Key, wrapping ErrKey. It never shows
// the key.
func badKey(secret config.Secret, reason string) error {
	e := config.Invalid("crypt", "Key", secret, reason)
	e.Err = ErrKey

	return e
}

// ErrDecrypt is the one error Decrypt returns, whatever the cause.
var ErrDecrypt = errors.New("crypt: cannot decrypt")

// MaxText is the longest text Decrypt reads, and so the longest Encrypt makes.
const MaxText = 1 << 20

// The parts of a message.
const (
	// version is the format of the messages Encrypt makes.
	version = 1
	// keySize is the length of an app key and of a purpose key.
	keySize = 32
	// idSize is the length of a key id.
	idSize = 4
	// headSize is the version and the key id.
	headSize = 1 + idSize
	// nonceSize is the length of the GCM nonce.
	nonceSize = 12
	// tagSize is the length of the GCM tag.
	tagSize = 16
	// overhead is what a message adds to the plain bytes.
	overhead = headSize + nonceSize + tagSize
	// maxPlain is the longest plain whose text fits in MaxText, a multiple
	// of 4, which base64 without padding decodes to MaxText/4*3 bytes.
	maxPlain = MaxText/4*3 - overhead
)

// info starts the HKDF info of every purpose key; the purpose follows it.
// It keeps the package's first name: changing it changes every key.
const info = "go.vel.build/velocity/crypto v1 purpose:"

// The crypto steps that cannot fail with a 32-byte key; tests replace them
// to reach the error paths.
var (
	extract  = hkdf.Extract[hash.Hash]
	expand   = hkdf.Expand[hash.Hash]
	newBlock = aes.NewCipher
)

// keyBytes is the encoding of Key and NewKey.
var keyBytes = base64.StdEncoding.Strict()

// text is the encoding of the messages.
var text = base64.RawURLEncoding.Strict()

// key is one app key.
type key struct {
	// head starts each message the key makes: the version, then the key id.
	head [headSize]byte
	// aead returns AES-256-GCM with the key for a purpose. A func holds the
	// secret it derives from, so fmt cannot print it.
	aead func(purpose string) (cipher.AEAD, error)
}

// Keyring encrypts and decrypts with the app key. Many goroutines can use
// one at once. Random nonces make a purpose key safe for about 2^32
// messages, so replace the key before that; text made with the replaced
// key then stops opening.
type Keyring struct {
	// cur is the key Encrypt and Decrypt use.
	cur *key
}

// New checks the key and returns a keyring. It fails with ErrKey on a
// missing, malformed, wrong-length or all-zero key.
func New(cfg Config) (*Keyring, error) {
	// Check the key.
	cur, err := parse(cfg.Key)
	if err != nil {
		return nil, err
	}

	return &Keyring{cur: cur}, nil
}

// parse decodes the key secret.
func parse(secret config.Secret) (*key, error) {
	// Refuse a missing key, or one with spaces or line breaks.
	s := secret.Reveal()
	if s == "" {
		return nil, badKey(secret, "must be set")
	}

	if strings.ContainsFunc(s, unicode.IsSpace) {
		return nil, badKey(secret, "contains whitespace")
	}

	// Decode it and check its length and bytes.
	b, err := keyBytes.DecodeString(s)
	if err != nil {
		return nil, badKey(secret, "is not base64")
	}

	if len(b) != keySize {
		return nil, badKey(secret, fmt.Sprintf("is %d bytes, not %d", len(b), keySize))
	}

	if [keySize]byte(b) == [keySize]byte{} {
		return nil, badKey(secret, "is all zeros")
	}

	// Extract once: it does not depend on the purpose. The app key is uniform
	// random bytes, so HKDF needs no salt (RFC 5869, section 3.1).
	prk, err := extract(sha256.New, b, nil)
	if err != nil {
		return nil, badKey(secret, err.Error())
	}

	// Name it by its hash.
	sum := sha256.Sum256(b)
	k := &key{head: [headSize]byte{version}, aead: derive(prk)}
	copy(k.head[1:], sum[:idSize])

	return k, nil
}

// derive returns a func that gives AES-256-GCM with the key for a purpose,
// expanded from prk.
func derive(prk []byte) func(purpose string) (cipher.AEAD, error) {
	return func(purpose string) (cipher.AEAD, error) {
		// Expand the purpose key.
		pk, err := expand(sha256.New, prk, info+purpose, keySize)
		if err != nil {
			return nil, err
		}

		block, err := newBlock(pk)
		if err != nil {
			return nil, err
		}

		return cipher.NewGCMWithRandomNonce(block)
	}
}

// Encrypt encrypts plain for purpose and returns URL-safe text.
func (k *Keyring) Encrypt(purpose string, plain []byte) (string, error) {
	// Refuse a keyring New did not make.
	if k == nil || k.cur == nil {
		return "", fmt.Errorf("%w: the keyring was not made by New", ErrKey)
	}

	// Refuse an empty purpose, and plain too long for Decrypt to read back.
	if purpose == "" {
		return "", fmt.Errorf("%w: empty purpose", ErrKey)
	}

	if len(plain) > maxPlain {
		return "", fmt.Errorf("crypt: encrypt: %d bytes of plain make text longer than MaxText", len(plain))
	}

	// Get the purpose key.
	aead, err := k.cur.aead(purpose)
	if err != nil {
		return "", fmt.Errorf("crypt: encrypt: %w", err)
	}

	// Seal plain after the head, which is authenticated too.
	msg := append(make([]byte, 0, overhead+len(plain)), k.cur.head[:]...)
	msg = aead.Seal(msg, nil, plain, k.cur.head[:])

	return text.EncodeToString(msg), nil
}

// Decrypt returns the plain bytes, or ErrDecrypt.
func (k *Keyring) Decrypt(purpose, s string) ([]byte, error) {
	// Refuse a keyring New did not make, an empty purpose, and text over
	// MaxText, before decoding. The decoder skips line breaks, so refuse
	// them to keep one text per message.
	if k == nil || k.cur == nil || purpose == "" || len(s) > MaxText || strings.ContainsAny(s, "\r\n") {
		return nil, ErrDecrypt
	}

	// Decode the text.
	msg, err := text.DecodeString(s)
	if err != nil || len(msg) < overhead {
		return nil, ErrDecrypt
	}

	// Check the head, so an unknown version or another key's id fails.
	if [headSize]byte(msg) != k.cur.head {
		return nil, ErrDecrypt
	}

	// Open the sealed part.
	aead, err := k.cur.aead(purpose)
	if err != nil {
		return nil, ErrDecrypt
	}

	plain, err := aead.Open(nil, nil, msg[headSize:], msg[:headSize])
	if err != nil {
		return nil, ErrDecrypt
	}

	return plain, nil
}

// NewKey returns a fresh key for APP_KEY.
func NewKey() string {
	// Read 32 random bytes. rand.Read never returns an error.
	var b [keySize]byte
	rand.Read(b[:])

	return keyBytes.EncodeToString(b[:])
}
