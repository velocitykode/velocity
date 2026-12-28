// Package token is the auth driver for one shared secret a caller sends as
// "Authorization: Bearer <secret>", such as a service's API token. Pass a
// Driver to auth.Middleware and guard the routes with auth.Required:
//
//	api := r.Group("/api", auth.Middleware(token.New(cfg.APIToken, "api")), auth.Required)
//
// A request with no Bearer token gets 401 with WWW-Authenticate: Bearer, and
// one with a wrong token gets Bearer error="invalid_token". The secret is
// compared in constant time, its length included.
package token

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/httphead"
)

// errToken is why Authenticate refuses a request; it wraps auth.ErrNoUser.
var errToken = fmt.Errorf("token: missing or wrong bearer token: %w", auth.ErrNoUser)

// Driver lets in a request that sends its secret, as its user.
type Driver struct {
	// sum is the SHA-256 of the secret, so a compare takes the same time
	// whatever the length sent.
	sum [sha256.Size]byte
	// user is the user ID a request with the secret gets.
	user string
	// empty is true when there is no secret: no request gets in.
	empty bool
}

// minSecret is the shortest secret New takes, so it cannot be guessed.
const minSecret = 32

// New returns a driver that lets in, as user, a request that sends secret as
// its Bearer token. An empty secret lets no request in. It panics at startup,
// not per request: "token: New with an empty user" when user is empty, and
// "token: secret must be at least 32 bytes" for a shorter secret.
func New(secret config.Secret, user string) *Driver {
	if user == "" {
		panic("token: New with an empty user")
	}

	text := secret.Reveal()
	if text != "" && len(text) < minSecret {
		panic("token: secret must be at least 32 bytes")
	}

	return &Driver{sum: sha256.Sum256([]byte(text)), user: user, empty: text == ""}
}

// Challenge returns Bearer (RFC 6750, section 3).
func (*Driver) Challenge() string { return "Bearer" }

// Authenticate returns the driver's user when the request sends the secret,
// or an error that wraps auth.ErrNoUser. It reads exactly one Authorization
// header: "Bearer", in any case, then one or more spaces and the secret
// (RFC 6750, section 2.1; RFC 9110, section 11.1).
func (d *Driver) Authenticate(r *http.Request) (string, error) {
	// Take the bearer token; an empty secret takes none.
	got, _, ok := httphead.Bearer(r.Header)
	if !ok || d.empty {
		return "", errToken
	}

	// Compare the sums in constant time, so the answer time says nothing
	// about the secret or its length.
	sum := sha256.Sum256([]byte(got))
	if subtle.ConstantTimeCompare(sum[:], d.sum[:]) != 1 {
		return "", errToken
	}

	return d.user, nil
}
