package auth

import (
	"net/http"
	"strings"

	"go.vel.build/velocity/session"
)

// testSession is the session driver's logic, for the tests of this package,
// which cannot import auth/session.
type testSession struct{}

// Challenge returns Session.
func (testSession) Challenge() string { return "Session" }

// Authenticate returns the session's user ID, or ErrNoUser.
func (testSession) Authenticate(r *http.Request) (string, error) {
	s := session.From(r)
	if s == nil {
		return "", ErrNoSession
	}

	id, ok := s.Get(UserKey)
	if !ok || id == "" {
		return "", ErrNoUser
	}

	return id, nil
}

// testBearer is a bearer driver for the tests of this package: the token
// good:<user> is user, any other token or scheme is no user.
type testBearer struct{}

// Challenge returns Bearer.
func (*testBearer) Challenge() string { return "Bearer" }

// Authenticate returns the user of a good:<user> token, or ErrNoUser.
func (*testBearer) Authenticate(r *http.Request) (string, error) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	user, good := strings.CutPrefix(token, "good:")
	if !ok || !strings.EqualFold(scheme, "Bearer") || !good || user == "" {
		return "", ErrNoUser
	}

	return user, nil
}
