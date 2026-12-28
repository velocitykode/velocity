package apikey

import (
	"net/http"
	"slices"
	"strconv"
	"strings"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

// errScope answers a key that lacks the route's scope.
var errScope = problem.New(problem.Forbidden, "apikey: the key lacks the scope this route needs")

// Scope returns a middleware that answers 403, with WWW-Authenticate:
// Bearer error="insufficient_scope" and the scopes, when the request came in
// with a key that has none of scopes (RFC 6750, section 3.1). A user signed
// in without a key passes: scopes limit keys, not users. A request with no
// user gets 401, as auth.Required answers. Put it after auth.Middleware.
// It panics with no scopes or one that is not a scope token (RFC 6749,
// section 3.3), at boot rather than per request.
func Scope(scopes ...string) web.Middleware {
	// Refuse a check that can never pass, or a scope no key can hold.
	if len(scopes) == 0 {
		panic("apikey: Scope with no scopes")
	}

	for _, s := range scopes {
		if !scopeToken(s) {
			panic("apikey: Scope " + strconv.Quote(s) + " is not a scope token")
		}
	}

	challenge := `Bearer error="insufficient_scope", scope="` + strings.Join(scopes, " ") + `"`

	return func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, r *http.Request) error {
			// Refuse a request with no user, as auth.Required does; let a
			// user with no key, or a key with a scope, through.
			key, ok := From(r)
			if !ok {
				return auth.Required(next)(w, r)
			}

			if slices.ContainsFunc(scopes, func(s string) bool { return slices.Contains(key.Scopes, s) }) {
				return next(w, r)
			}

			w.Header().Set("WWW-Authenticate", challenge)

			return errScope
		}
	}
}
