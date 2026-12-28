// Package auth says who a request is from, and whether they may act.
//
// A Driver finds the user: session.Driver, from auth/session, reads it from
// the session, a jwt.Driver, from auth/jwt, from a signed Bearer token, a
// token.Driver, from auth/token, from one shared Bearer secret, and the
// apikey.Keys of auth/apikey from a per-user API key. Middleware puts the
// user on the request and User reads it. Required answers 401 when there is
// no user; Allow answers 403 when a Policy says no. First tries several
// drivers in turn.
//
//	r.Use(sessions.Middleware, auth.Middleware(session.Driver))
//	r.Handle("GET /dashboard", dashboard, auth.Required)
//
// Every request with a user has a Caller, who acted: a user, a service, or
// an agent acting for a user. Middleware writes it on each log line of the
// request, as caller=agent:triage-bot for=u_7Q2M via=apikey:3QZP7TJ4WLMR5XNV,
// and CallerOf reads it. A driver that is an Identifier names the caller;
// for any other, the user is the caller.
//
// A browser app on another origin that calls a JWT group needs that origin
// in web's trusted origins (the app's WebTrustedOrigins, or Router.Origins).
// That list applies to every route, so the origin can then also send cookie
// requests, such as POST /logout, with the user's session cookie.
package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

// Driver finds the user a request is from. A driver is a value the app passes
// to Middleware, not one config picks, since routes can use several at once.
type Driver interface {
	// Authenticate returns the user ID. An error that wraps ErrNoUser means
	// no user; any other, such as ErrNoSession, fails the request.
	Authenticate(r *http.Request) (string, error)
	// Challenge returns the challenge Required names in WWW-Authenticate:
	// a scheme, such as Bearer, with params when the driver has them, such
	// as Bearer resource_metadata="...", or "" for none.
	Challenge() string
}

// ErrNoUser is the error when a request carries no valid user.
var ErrNoUser = errors.New("auth: no user")

// The errors Required and Allow return, of class 401 and 403.
var (
	// errUnauthenticated answers a request with no user.
	errUnauthenticated = problem.New(problem.Unauthenticated, "auth: no user")
	// errForbidden answers a user a policy refuses.
	errForbidden = problem.New(problem.Forbidden, "auth: not allowed")
)

// stateKey is the context key of the request's auth state.
type stateKey struct{}

// state is who the request is from. Login and Logout change it, so User sees
// the change later in the same request.
type state struct {
	// user is the user ID, or "" for no user.
	user string
	// challenge is the WWW-Authenticate scheme of the driver, or "".
	challenge string
	// header is the response's header map, for Allow, which has no writer.
	header http.Header
	// caller is who acted, and detail the Identifier's own value.
	caller Caller
	detail any
	// scopes are the credential's scopes; nil holds none.
	scopes []string
	// unscoped makes Need pass whatever the scopes.
	unscoped bool
	// expires is when the credential stops working, as its driver
	// recorded it, or zero.
	expires time.Time
}

// Middleware puts the driver's user on each request, and its caller on each
// log line written with the request's context. A driver error that does not
// wrap ErrNoUser fails the request, and a nil d panics.
func Middleware(d Driver) web.Middleware {
	// Refuse a middleware that cannot answer, at boot, not per request.
	if d == nil {
		panic("auth: Middleware with a nil driver")
	}

	// Take the challenge Required sends.
	challenge := d.Challenge()

	return func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, r *http.Request) error {
			// Ask the driver: an error that wraps ErrNoUser, as all
			// attacker input does, means no user. The inner Middleware
			// decides when there are two.
			sctx, expires := authctx.Expiring(r.Context())
			id, err := identify(d, r.WithContext(sctx))
			if err != nil {
				if !errors.Is(err, ErrNoUser) {
					return err
				}

				id = Identity{}
				refused(r, challenge)
			}

			// Name the caller on every log line of the request, once when
			// an outer Middleware named the same one.
			ctx := r.Context()
			if outer := stateOf(r); id.User != "" && (outer == nil || outer.user == "" || outer.caller != id.Caller) {
				ctx = log.With(ctx, logPairs(id.Caller)...)
			}

			// Run the handler with the user on the request.
			st := &state{user: id.User, challenge: challenge, header: w.Header(), caller: id.Caller, detail: id.Detail, scopes: slices.Clone(id.Scopes), unscoped: id.Unscoped}
			if id.User != "" {
				st.expires = expires()
			}

			return next(w, r.WithContext(context.WithValue(ctx, stateKey{}, st)))
		}
	}
}

// become makes st the identity of user and caller, with no detail and no
// scope: a new identity never keeps the old credential's.
func (st *state) become(user string, caller Caller) {
	st.user, st.caller, st.detail, st.scopes, st.unscoped, st.expires = user, caller, nil, nil, false, time.Time{}
}

// Required answers 401 when the request has no user, with the driver's
// WWW-Authenticate challenge, such as Bearer behind the JWT driver.
func Required(next web.Handler) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		// Let a known user through.
		if _, ok := User(r); ok {
			return next(w, r)
		}

		return unauthenticated(r)
	}
}

// unauthenticated sets the driver's challenge on the response and returns the
// 401 error.
func unauthenticated(r *http.Request) error {
	// Name the driver's challenge (RFC 9110, section 15.5.2), if it has
	// one. For Bearer, only a refused Bearer token gets invalid_token, the
	// driver's params kept; no credentials or another scheme get the
	// challenge as it is (RFC 6750, section 3.1).
	if st := stateOf(r); st != nil && st.challenge != "" {
		challenge := st.challenge
		scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if bearer(challenge) && strings.EqualFold(scheme, "Bearer") {
			challenge = withParams(challenge, `error="invalid_token"`)
		}

		st.header.Set("WWW-Authenticate", challenge)
	}

	return errUnauthenticated
}

// User returns the request's user ID. The same call works on every driver.
func User(r *http.Request) (string, bool) {
	// Read the state Middleware put on the request; none is no user.
	st := stateOf(r)
	if st == nil || st.user == "" {
		return "", false
	}

	return st.user, true
}

// stateOf returns the request's auth state, or nil when Middleware did not run.
func stateOf(r *http.Request) *state {
	// A missing value leaves st nil.
	st, _ := r.Context().Value(stateKey{}).(*state)

	return st
}

// Policy reports whether userID may act on v.
type Policy[T any] func(userID string, v T) bool

// Allow returns nil when p allows the request's user on v. Without a user it
// returns an error of class problem.Unauthenticated (401); when p says no, or
// p is nil, one of class problem.Forbidden (403).
func Allow[T any](r *http.Request, p Policy[T], v T) error {
	// Ask who first: no user is 401, not 403, with the driver's challenge.
	id, ok := User(r)
	if !ok {
		return unauthenticated(r)
	}

	// Then ask the policy.
	if p == nil || !p(id, v) {
		return errForbidden
	}

	return nil
}
