package auth_test

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/token"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
	"go.vel.build/velocity/webtest"
)

// needRoutes returns a router whose routes behind d need apps:read, and
// apps:read with apps:deploy.
func needRoutes(t *testing.T, d auth.Driver) *web.Router {
	r := testkit.Router(t)
	r.Handle("GET /deploy", func(w http.ResponseWriter, req *http.Request) error {
		return auth.Need(req.Context(), "apps:read", "apps:deploy")
	}, auth.Middleware(d), auth.Required)
	r.Handle("GET /read", func(w http.ResponseWriter, req *http.Request) error {
		return auth.Need(req.Context(), "apps:read")
	}, auth.Middleware(d), auth.Required)

	return r
}

// TestNeedFailsClosed checks that Need refuses a restricted credential and
// a driver that sets no scopes, passes a held scope and an Unscoped driver,
// and puts every needed scope in one parameterised challenge.
func TestNeedFailsClosed(t *testing.T) {
	const meta = `Bearer resource_metadata="https://x.test/.well-known/oauth-protected-resource/mcp"`

	// A restricted credential, as apikey's Identify gives it.
	key := identifier{challenge: meta, id: auth.Identity{User: "u1", Caller: auth.Caller{Kind: auth.KindUser, ID: "u1"}, Scopes: []string{"apps:read"}}}

	// Held passes; missing is 403 naming both scopes, the driver's params
	// kept.
	c := webtest.New(t, needRoutes(t, key))
	c.Bearer("k").Get("/read").Status(http.StatusOK)
	want := `Bearer error="insufficient_scope", scope="apps:read apps:deploy", resource_metadata="https://x.test/.well-known/oauth-protected-resource/mcp"`
	c.Bearer("k").Get("/deploy").Status(http.StatusForbidden).HeaderIs("WWW-Authenticate", want)

	// A static token, a JWT and a plain driver such as the session's set no
	// scopes: they hold none.
	tok := token.New(config.NewSecret("s3cret-0123456789abcdef0123456789abcdef"), "svc")
	webtest.New(t, needRoutes(t, tok)).Bearer("s3cret-0123456789abcdef0123456789abcdef").Get("/read").Status(http.StatusForbidden).HeaderIs("WWW-Authenticate", `Bearer error="insufficient_scope", scope="apps:read"`)

	j := appJWT(t)
	jt, err := j.Issue("u1")
	if err != nil {
		t.Fatal(err)
	}

	webtest.New(t, needRoutes(t, j)).Bearer(jt).Get("/read").Status(http.StatusForbidden)
	webtest.New(t, needRoutes(t, plain{user: "u1"})).Get("/read").Status(http.StatusForbidden).HeaderIs("WWW-Authenticate", "")

	// Unscoped passes them, on purpose.
	webtest.New(t, needRoutes(t, auth.Unscoped(tok))).Bearer("s3cret-0123456789abcdef0123456789abcdef").Get("/deploy").Status(http.StatusOK)
	webtest.New(t, needRoutes(t, auth.Unscoped(plain{user: "u1"}))).Get("/deploy").Status(http.StatusOK)
}

// TestNeedErrors checks Need's errors: no user is 401, missing scopes a
// *ScopeError of class 403 naming the missing ones once.
func TestNeedErrors(t *testing.T) {
	// No Middleware at all, and a Middleware with no user.
	if err := auth.Need(t.Context(), "a"); !errors.Is(err, problem.Unauthenticated) {
		t.Errorf("no state = %v", err)
	}

	r := testkit.Router(t)
	var got error
	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
		got = auth.Need(req.Context(), "a", "b", "c")
		return nil
	}, auth.Middleware(identifier{id: auth.Identity{User: "u1", Scopes: []string{"b"}}}))
	r.Handle("GET /none", func(w http.ResponseWriter, req *http.Request) error {
		return auth.Need(req.Context(), "a")
	}, auth.Middleware(plain{}))

	webtest.New(t, r).Get("/").Status(http.StatusOK)
	se, ok := errors.AsType[*auth.ScopeError](got)
	if !ok || !slices.Equal(se.Missing, []string{"a", "c"}) || !slices.Equal(se.Need, []string{"a", "b", "c"}) || !errors.Is(got, problem.Forbidden) {
		t.Fatalf("missing = %#v", got)
	}

	if se.Error() != "auth: the credential lacks scope a c" {
		t.Errorf("text = %q", se.Error())
	}

	webtest.New(t, r).Get("/none").Status(http.StatusUnauthorized)

	// A scope that is not a scope token panics before any check, so it
	// never reaches the challenge; "" too.
	ctx := authctx.With(t.Context(), "u1", auth.Caller{}, []string{""})
	for _, bad := range []string{`x", resource_metadata="https://evil`, "a b", `a\`, "é", ""} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Need(%q) did not panic", bad)
				}
			}()

			auth.Need(ctx, bad)
		}()
	}
}

// TestUnscoped checks Unscoped forwards the driver's challenge, user and
// errors, marks a plain driver's identity too, and refuses nil.
func TestUnscoped(t *testing.T) {
	d := auth.Unscoped(identifier{challenge: "Bearer", id: auth.Identity{User: "u1"}})
	if d.Challenge() != "Bearer" {
		t.Errorf("challenge = %q", d.Challenge())
	}

	if u, err := d.Authenticate(nil); u != "u1" || err != nil {
		t.Errorf("authenticate = %q, %v", u, err)
	}

	id, err := d.(auth.Identifier).Identify(nil)
	if err != nil || !id.Unscoped || id.User != "u1" {
		t.Errorf("identify = %+v, %v", id, err)
	}

	bad := auth.Unscoped(identifier{err: auth.ErrNoUser})
	if id, err := bad.(auth.Identifier).Identify(nil); !errors.Is(err, auth.ErrNoUser) || id.Unscoped {
		t.Errorf("error = %+v, %v", id, err)
	}

	defer func() {
		if recover() == nil {
			t.Error("Unscoped(nil) did not panic")
		}
	}()

	auth.Unscoped(nil)
}

// TestScopesUserOf checks Scopes and UserOf on requests with and without a
// user.
func TestScopesUserOf(t *testing.T) {
	type seen struct {
		scopes []string
		all    bool
		user   string
		ok     bool
	}

	var got seen
	look := func(w http.ResponseWriter, req *http.Request) error {
		got.scopes, got.all = auth.Scopes(req)
		got.user, got.ok = auth.UserOf(req.Context())
		return nil
	}

	r := testkit.Router(t)
	r.Handle("GET /key", look, auth.Middleware(identifier{id: auth.Identity{User: "u1", Scopes: []string{"x"}}}))
	r.Handle("GET /all", look, auth.Middleware(auth.Unscoped(plain{user: "u2"})))
	r.Handle("GET /none", look, auth.Middleware(plain{}))
	r.Handle("GET /bare", look)

	c := webtest.New(t, r)
	c.Get("/key").Status(http.StatusOK)
	got.scopes[0] = "changed"
	c.Get("/key").Status(http.StatusOK)
	if !slices.Equal(got.scopes, []string{"x"}) || got.all || got.user != "u1" || !got.ok {
		t.Errorf("key = %+v", got)
	}

	c.Get("/all").Status(http.StatusOK)
	if got.scopes != nil || !got.all || got.user != "u2" {
		t.Errorf("unscoped = %+v", got)
	}

	for _, p := range []string{"/none", "/bare"} {
		c.Get(p).Status(http.StatusOK)
		if got.scopes != nil || got.all || got.user != "" || got.ok {
			t.Errorf("%s = %+v", p, got)
		}
	}
}

// TestInvalidTokenParams checks a refused Bearer token keeps the driver's
// params beside invalid_token, emits TokenRejected by scheme alone, and
// that the caller's via is the scheme alone.
func TestInvalidTokenParams(t *testing.T) {
	var failed testkit.Got[auth.TokenRejected]
	stop := testkit.Events(t, failed.Listener())

	const ch = `Bearer realm="a, b", resource_metadata="https://x.test/m"`
	d := identifier{challenge: ch, err: auth.ErrNoUser}
	r := testkit.Router(t)
	r.Handle("GET /x", func(http.ResponseWriter, *http.Request) error { return nil }, auth.Middleware(d), auth.Required)
	r.Handle("GET /via", func(w http.ResponseWriter, req *http.Request) error {
		return web.JSON(w, auth.CallerOf(req))
	}, auth.Middleware(plain{user: "u1", challenge: ch}))

	c := webtest.New(t, r)
	c.Bearer("bad").Get("/x").Status(http.StatusUnauthorized).HeaderIs("WWW-Authenticate", `Bearer error="invalid_token", realm="a, b", resource_metadata="https://x.test/m"`)
	c.Get("/x").Status(http.StatusUnauthorized).HeaderIs("WWW-Authenticate", ch)
	stop()

	if got := failed.List(); len(got) != 1 || got[0].Scheme != "Bearer" {
		t.Fatalf("rejected %+v", got)
	}

	var caller auth.Caller
	c.Get("/via").Status(http.StatusOK).JSON(&caller)
	if caller.Via != "bearer" {
		t.Errorf("via = %q", caller.Via)
	}
}
