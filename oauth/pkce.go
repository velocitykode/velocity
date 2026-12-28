package oauth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
)

// The lengths of a PKCE code verifier and challenge (RFC 7636, section
// 4.1): 43 to 128 unreserved characters; an S256 challenge is 43.
const (
	minVerifier = 43
	maxVerifier = 128
)

// unreservedOnly reports whether s is minVerifier to maxVerifier of
// A-Z, a-z, 0-9, "-", ".", "_" and "~" (RFC 7636, section 4.1).
func unreservedOnly(s string) bool {
	if len(s) < minVerifier || len(s) > maxVerifier {
		return false
	}

	for _, c := range []byte(s) {
		if !unreserved(c) {
			return false
		}
	}

	return true
}

// unreserved reports whether c is an unreserved URI character (RFC 3986,
// section 2.3).
func unreserved(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~'
}

// s256 returns the S256 challenge of verifier (RFC 7636, section 4.2).
func s256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// pkceOK reports whether verifier is well formed and its S256 challenge is
// challenge, compared in constant time.
func pkceOK(verifier, challenge string) bool {
	return unreservedOnly(verifier) && subtle.ConstantTimeCompare([]byte(s256(verifier)), []byte(challenge)) == 1
}
