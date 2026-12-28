package auth

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"go.vel.build/velocity/internal/httphead"
	"go.vel.build/velocity/problem"
)

// ScopeError is the error Need returns when the credential lacks scopes.
// It is of class problem.Forbidden (403).
type ScopeError struct {
	// Missing are the scopes the call needs that the credential lacks.
	Missing []string
	// Need are all the scopes the call needs, which the challenge names.
	Need []string
}

// Error returns the message.
func (e *ScopeError) Error() string {
	return "auth: the credential lacks scope " + strings.Join(e.Missing, " ")
}

// Unwrap returns the 403 problem, so web answers 403.
func (e *ScopeError) Unwrap() error { return errScope }

// errScope is the problem a ScopeError wraps.
var errScope = problem.New(problem.Forbidden, "auth: insufficient scope")

// Scopes returns the scopes the request's credential holds, and all true
// when it came through Unscoped. No user holds none.
func Scopes(r *http.Request) (scopes []string, all bool) {
	st := stateOf(r)
	if st == nil || st.user == "" {
		return nil, false
	}

	return slices.Clone(st.scopes), st.unscoped
}

// Unscoped returns d with each identity it finds marked Unscoped, so Need
// passes it whatever the scopes, such as a signed-in browser on the app's
// own pages. Never wrap a driver on a route that agents call.
func Unscoped(d Driver) Driver {
	if d == nil {
		panic("auth: Unscoped with a nil driver")
	}

	return unscoped{d}
}

// unscoped is the driver Unscoped returns.
type unscoped struct{ d Driver }

// Challenge returns the wrapped driver's challenge.
func (u unscoped) Challenge() string { return u.d.Challenge() }

// Authenticate returns the wrapped driver's user.
func (u unscoped) Authenticate(r *http.Request) (string, error) { return u.d.Authenticate(r) }

// Identify returns the wrapped driver's identity, marked Unscoped.
func (u unscoped) Identify(r *http.Request) (Identity, error) {
	id, err := identify(u.d, r)
	if err != nil {
		return Identity{}, err
	}

	id.Unscoped = true

	return id, nil
}

// Need returns nil when the credential of ctx holds every one of scopes, or
// came through Unscoped. An identity with no scopes holds none. Without a
// user it returns an error of class problem.Unauthenticated; when scopes
// are missing, a *ScopeError, and it sets the 403's WWW-Authenticate to the
// driver's challenge with error="insufficient_scope" and all of scopes (RFC
// 6750, section 3.1). A scope that is not a scope token (RFC 6749, section
// 3.3), "" included, panics before any check. Need is all-of; apikey.Scope
// is any-of over keys.
func Need(ctx context.Context, scopes ...string) error {
	// A scope that is not a scope token is the route's bug: panic, as
	// apikey.Scope does, so it can never add a param to the challenge.
	for _, s := range scopes {
		if !scopeToken(s) {
			panic("auth: Need with " + strconv.Quote(s) + ", which is not a scope token")
		}
	}

	// No user is 401.
	st, _ := ctx.Value(stateKey{}).(*state)
	if st == nil || st.user == "" {
		return errUnauthenticated
	}

	// Only an identity Unscoped marked passes unchecked; a driver that
	// sets nothing holds no scope, so Need fails closed.
	if st.unscoped {
		return nil
	}

	// Collect every missing scope, so one challenge names them all.
	var missing []string
	for _, s := range scopes {
		if !slices.Contains(st.scopes, s) {
			missing = append(missing, s)
		}
	}

	if len(missing) == 0 {
		return nil
	}

	// Challenge with the driver's own parameters, such as resource_metadata.
	if bearer(st.challenge) && st.header != nil {
		st.header.Set("WWW-Authenticate", withParams(st.challenge, `error="insufficient_scope"`, `scope="`+strings.Join(scopes, " ")+`"`))
	}

	return &ScopeError{Missing: missing, Need: scopes}
}

// scopeToken reports whether s is a scope token: one or more printable
// ASCII characters other than space, " and \ (RFC 6749, section 3.3).
func scopeToken(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(c rune) bool { return c < 0x21 || c > 0x7e || c == '"' || c == '\\' })
}

// bearer reports whether challenge is of the Bearer scheme.
func bearer(challenge string) bool {
	return strings.EqualFold(schemeOf(challenge), "Bearer")
}

// withParams returns challenge with params put first after the scheme, and
// the challenge's own params kept unless one of params has the same name.
// A challenge whose params do not parse keeps none of them.
func withParams(challenge string, params ...string) string {
	// Split the scheme from its params.
	scheme, rest, _ := strings.Cut(challenge, " ")
	own, _ := httphead.Params(rest)

	// Keep the driver's params the new ones do not replace.
	all := slices.Clone(params)
	for _, p := range own {
		if !slices.ContainsFunc(params, func(q string) bool { return strings.EqualFold(q[:strings.IndexByte(q, '=')], p.Name) }) {
			all = append(all, p.Raw)
		}
	}

	return scheme + " " + strings.Join(all, ", ")
}

// schemeOf returns challenge's scheme, without its params.
func schemeOf(challenge string) string {
	scheme, _, _ := strings.Cut(challenge, " ")

	return scheme
}

// UserOf returns the user of the request ctx serves, and false for none:
// what a tool or a handler reads when it has a ctx, not a request.
func UserOf(ctx context.Context) (string, bool) {
	st, _ := ctx.Value(stateKey{}).(*state)
	if st == nil || st.user == "" {
		return "", false
	}

	return st.user, true
}
