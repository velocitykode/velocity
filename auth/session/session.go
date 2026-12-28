// Package session is the auth driver that reads the user ID auth.Login put
// in the session. Pass Driver to auth.Middleware, after the session
// middleware:
//
//	r.Use(sessions.Middleware, auth.Middleware(session.Driver))
//
// Without the session middleware, auth.Middleware answers 500.
package session

import (
	"net/http"

	"go.vel.build/velocity/auth"
	sessions "go.vel.build/velocity/session"
)

// Driver reads the user ID from the session.
var Driver auth.Driver = driver{}

// driver is the session auth.Driver.
type driver struct{}

// Challenge returns Session. No registered scheme fits a cookie or form
// login (IANA HTTP Authentication Scheme Registry), so it is an unregistered
// token (RFC 9110, section 11.1); provisional.
func (driver) Challenge() string { return "Session" }

// Authenticate returns the session's user ID, auth.ErrNoUser when it holds
// none, or auth.ErrNoSession when the session middleware did not run.
func (driver) Authenticate(r *http.Request) (string, error) {
	// Take the session; without it, the wiring is wrong.
	s := sessions.From(r)
	if s == nil {
		return "", auth.ErrNoSession
	}

	// Read the user auth.Login put there.
	id, ok := s.Get(auth.UserKey)
	if !ok || id == "" {
		return "", auth.ErrNoUser
	}

	return id, nil
}
