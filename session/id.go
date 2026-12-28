package session

import (
	"crypto/rand"
	"encoding/hex"
)

// idBytes is how many random bytes a session ID has.
const idBytes = 32

// newID returns a fresh session ID: 32 bytes from crypto/rand as lowercase
// hex.
func newID() string {
	// Read the bytes and spell them in hex.
	var b [idBytes]byte
	rand.Read(b[:])

	return hex.EncodeToString(b[:])
}

// ValidID reports whether id has the shape of a session ID: 64 lowercase
// hex digits. A Store can use it to refuse any other name.
func ValidID(id string) bool {
	// Check the length, then each digit.
	if len(id) != 2*idBytes {
		return false
	}

	for _, c := range []byte(id) {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}

	return true
}
