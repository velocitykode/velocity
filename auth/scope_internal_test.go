package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"go.vel.build/velocity/internal/authctx"
)

// TestWithParams checks the new params come first and replace the
// driver's of the same name, quoted commas stay inside their param, and a
// challenge that does not parse keeps none of its params.
func TestWithParams(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"Bearer", `Bearer error="x"`},
		{`Bearer realm="a, b"`, `Bearer error="x", realm="a, b"`},
		{`Bearer error="old", Scope=y`, `Bearer error="x", Scope=y`},
		{`Bearer ERROR="old"`, `Bearer error="x"`},
		{`Bearer realm="a\"b"`, `Bearer error="x", realm="a\"b"`},
		{`Bearer realm="open`, `Bearer error="x"`},
	} {
		if got := withParams(tc.in, `error="x"`); got != tc.want {
			t.Errorf("withParams(%s) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

// TestAuthctxWith checks authctx.With gives a ctx that Need, UserOf and
// CallerFrom read as a request's.
func TestAuthctxWith(t *testing.T) {
	c := Caller{Kind: KindAgent, ID: "bot", For: "u1", Via: "oauth:g1"}
	ctx := authctx.With(t.Context(), "u1", c, []string{"apps:deploy"})
	if u, ok := UserOf(ctx); !ok || u != "u1" {
		t.Errorf("UserOf = %q, %v", u, ok)
	}

	if got := callerFrom(ctx); got != c {
		t.Errorf("caller = %+v", got)
	}

	if err := Need(ctx, "apps:deploy"); err != nil {
		t.Errorf("Need held = %v", err)
	}

	se, ok := Need(ctx, "apps:delete").(*ScopeError)
	if !ok || !slices.Equal(se.Missing, []string{"apps:delete"}) {
		t.Errorf("Need missing = %v", se)
	}

	// A caller of another type is no caller.
	if got := callerFrom(authctx.With(t.Context(), "u1", "x", nil)); got != (Caller{}) {
		t.Errorf("odd caller = %+v", got)
	}
}

// TestLoginDropsScopes checks Login and Logout in a request that came with
// a scoped or Unscoped credential keep none of its scopes.
func TestLoginDropsScopes(t *testing.T) {
	m := newManager(t, "cookie")
	_, err := chain(m, func(w http.ResponseWriter, r *http.Request) error {
		st := &state{user: "k1", scopes: []string{"a"}, unscoped: true, detail: "key"}
		r = r.WithContext(context.WithValue(r.Context(), stateKey{}, st))
		if err := Login(w, r, "u1"); err != nil {
			return err
		}

		if _, ok := Need(r.Context(), "a").(*ScopeError); !ok || st.scopes != nil || st.unscoped || st.detail != nil {
			t.Errorf("after Login: %+v", st)
		}

		st.scopes, st.unscoped = []string{"a"}, true
		if err := Logout(w, r); err != nil {
			return err
		}

		if st.scopes != nil || st.unscoped || st.user != "" {
			t.Errorf("after Logout: %+v", st)
		}

		return nil
	}, httptest.NewRequest("POST", "/", nil), nil)
	if err != nil {
		t.Fatal(err)
	}
}

// expiring lets in user, recording at as its credential's expiry; with no
// user it records at and finds no one.
type expiring struct {
	user string
	at   time.Time
}

func (expiring) Challenge() string { return "Bearer" }
func (d expiring) Authenticate(r *http.Request) (string, error) {
	authctx.Expires(r.Context(), d.at)
	if d.user == "" {
		return "", ErrNoUser
	}

	return d.user, nil
}

// TestAuthctxExpiry checks the expiry a driver records reaches
// authctx.Expiry for a found user only, and a new identity drops it.
func TestAuthctxExpiry(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	for _, d := range []expiring{{"u1", at}, {"", at}} {
		var got time.Time
		var st *state
		h := Middleware(d)(func(_ http.ResponseWriter, r *http.Request) error {
			got, st = authctx.Expiry(r.Context()), stateOf(r)

			return nil
		})
		if err := h(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil)); err != nil {
			t.Fatal(err)
		}

		if want := map[bool]time.Time{true: at}[d.user != ""]; !got.Equal(want) {
			t.Errorf("user %q: expiry %v, want %v", d.user, got, want)
		}

		st.become("u2", Caller{Kind: KindUser, ID: "u2", Via: "session"})
		if !st.expires.IsZero() {
			t.Errorf("after become: %v", st.expires)
		}
	}

	// No request state, and a slot no driver filled, are no expiry.
	if got := authctx.Expiry(t.Context()); !got.IsZero() {
		t.Errorf("no state: %v", got)
	}

	if _, read := authctx.Expiring(t.Context()); !read().IsZero() {
		t.Errorf("empty slot: %v", read())
	}
}
