package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/problem"
)

// serve sends req to h and returns the response.
func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	return w
}

// whoami answers the request's user, or "-".
func whoami(w http.ResponseWriter, r *http.Request) error {
	id, ok := User(r)
	if !ok {
		id = "-"
	}

	_, err := io.WriteString(w, id)

	return err
}

// driverFunc is a Driver from a function, with no challenge.
type driverFunc func(r *http.Request) (string, error)

func (f driverFunc) Authenticate(r *http.Request) (string, error) { return f(r) }
func (f driverFunc) Challenge() string                            { return "" }

func TestUserWithoutMiddleware(t *testing.T) {
	if id, ok := User(httptest.NewRequest("GET", "/", nil)); ok || id != "" {
		t.Fatalf("User = %q, %v", id, ok)
	}
}

func TestMiddlewarePutsUser(t *testing.T) {
	cases := []struct {
		name   string
		driver driverFunc
		want   string
		status int
	}{
		{"user", func(*http.Request) (string, error) { return "u1", nil }, "u1", 200},
		{"empty id", func(*http.Request) (string, error) { return "", nil }, "-", 200},
		{"no user", func(*http.Request) (string, error) { return "", ErrNoUser }, "-", 200},
		{"wrapped no user", func(*http.Request) (string, error) { return "", fmt.Errorf("bad: %w", ErrNoUser) }, "-", 200},
		// An id next to ErrNoUser is still no user.
		{"id with no user", func(*http.Request) (string, error) { return "admin", ErrNoUser }, "-", 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := testkit.Router(t)
			r.Handle("GET /", whoami, Middleware(c.driver))

			w := serve(r, httptest.NewRequest("GET", "/", nil))
			if w.Code != c.status || w.Body.String() != c.want {
				t.Fatalf("got %d %q, want %d %q", w.Code, w.Body, c.status, c.want)
			}
		})
	}
}

func TestMiddlewareFailsOnDriverFault(t *testing.T) {
	// A driver fault, such as a store that is down, is not "no user".
	down := errors.New("user store down")
	r := testkit.Router(t)
	r.Handle("GET /", whoami, Middleware(driverFunc(func(*http.Request) (string, error) { return "", down })))

	testkit.WantProblem(t, serve(r, httptest.NewRequest("GET", "/", nil)), 500, "internal")
}

func TestInnerMiddlewareDecides(t *testing.T) {
	// A global driver finds u1; a group driver finds nobody.
	r := testkit.Router(t)
	r.Use(Middleware(driverFunc(func(*http.Request) (string, error) { return "u1", nil })))
	r.Handle("GET /outer", whoami)
	r.Group("/inner", Middleware(driverFunc(func(*http.Request) (string, error) { return "", ErrNoUser }))).Handle("GET /x", whoami, Required)

	if w := serve(r, httptest.NewRequest("GET", "/outer", nil)); w.Body.String() != "u1" {
		t.Fatalf("outer = %q", w.Body)
	}

	testkit.WantProblem(t, serve(r, httptest.NewRequest("GET", "/inner/x", nil)), 401, "unauthenticated")
}

func TestRequired(t *testing.T) {
	user := driverFunc(func(*http.Request) (string, error) { return "u1", nil })
	nobody := driverFunc(func(*http.Request) (string, error) { return "", ErrNoUser })

	r := testkit.Router(t)
	r.Handle("GET /user", whoami, Middleware(user), Required)
	r.Handle("GET /nobody", whoami, Middleware(nobody), Required)
	r.Handle("GET /bare", whoami, Required)

	// A user passes.
	if w := serve(r, httptest.NewRequest("GET", "/user", nil)); w.Code != 200 || w.Body.String() != "u1" {
		t.Fatalf("user: %d %q", w.Code, w.Body)
	}

	// No user is 401, with no bearer challenge from a non-bearer driver.
	w := serve(r, httptest.NewRequest("GET", "/nobody", nil))
	testkit.WantProblem(t, w, 401, "unauthenticated")
	if h := w.Header().Get("WWW-Authenticate"); h != "" {
		t.Fatalf("WWW-Authenticate = %q", h)
	}

	// Without Middleware there is no user: closed, not open.
	testkit.WantProblem(t, serve(r, httptest.NewRequest("GET", "/bare", nil)), 401, "unauthenticated")
}

func TestRequiredError(t *testing.T) {
	// Required's error has class Unauthenticated for app code to match.
	err := Required(whoami)(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if !errors.Is(err, problem.Unauthenticated) {
		t.Fatalf("err = %v", err)
	}
}

// post is a thing a policy guards.
type post struct{ author string }

// canEdit lets authors edit their own posts.
func canEdit(userID string, p post) bool { return p.author == userID }

func TestAllow(t *testing.T) {
	user := driverFunc(func(r *http.Request) (string, error) {
		if id := r.Header.Get("X-User"); id != "" {
			return id, nil
		}

		return "", ErrNoUser
	})

	edit := func(w http.ResponseWriter, r *http.Request) error {
		if err := Allow(r, canEdit, post{author: "u1"}); err != nil {
			return err
		}

		return whoami(w, r)
	}

	never := func(w http.ResponseWriter, r *http.Request) error {
		return Allow[post](r, nil, post{author: "u1"})
	}

	r := testkit.Router(t)
	r.Handle("GET /edit", edit, Middleware(user))
	r.Handle("GET /never", never, Middleware(user))
	r.Handle("GET /bare", edit)

	// req returns a request from userID, or from nobody.
	req := func(path, userID string) *http.Request {
		q := httptest.NewRequest("GET", path, nil)
		if userID != "" {
			q.Header.Set("X-User", userID)
		}

		return q
	}

	// The author may edit.
	if w := serve(r, req("/edit", "u1")); w.Code != 200 || w.Body.String() != "u1" {
		t.Fatalf("author: %d %q", w.Code, w.Body)
	}

	// Another user is 403; nobody is 401, not 403.
	testkit.WantProblem(t, serve(r, req("/edit", "u2")), 403, "forbidden")
	testkit.WantProblem(t, serve(r, req("/edit", "")), 401, "unauthenticated")
	testkit.WantProblem(t, serve(r, req("/bare", "u1")), 401, "unauthenticated")

	// A nil policy allows no one.
	testkit.WantProblem(t, serve(r, req("/never", "u1")), 403, "forbidden")
}

func TestAllowErrorClasses(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)

	// No user is Unauthenticated.
	if err := Allow(r, canEdit, post{}); !errors.Is(err, problem.Unauthenticated) {
		t.Fatalf("no user: %v", err)
	}

	// A refusal is Forbidden.
	r = r.WithContext(withState(r, "u1"))
	if err := Allow(r, canEdit, post{author: "u2"}); !errors.Is(err, problem.Forbidden) {
		t.Fatalf("refused: %v", err)
	}
}

// withState returns r's context with userID as the auth state.
func withState(r *http.Request, userID string) context.Context {
	return context.WithValue(r.Context(), stateKey{}, &state{user: userID})
}

// guarded is a thing a policy guards, by pointer.
type guarded struct{ owner string }

func TestAllowFailsClosed(t *testing.T) {
	calls := 0
	owner := func(userID string, g *guarded) bool {
		calls++
		return g.owner == userID // panics on a nil *guarded
	}

	empty := driverFunc(func(*http.Request) (string, error) { return "", nil })
	someone := driverFunc(func(*http.Request) (string, error) { return "u1", nil })

	handler := func(g *guarded) func(http.ResponseWriter, *http.Request) error {
		return func(w http.ResponseWriter, r *http.Request) error {
			if err := Allow(r, owner, g); err != nil {
				return err
			}

			return whoami(w, r)
		}
	}

	r := testkit.Router(t)
	r.Handle("GET /bare", handler(&guarded{owner: ""}))
	r.Handle("GET /empty", handler(&guarded{owner: ""}), Middleware(empty))
	r.Handle("GET /nil", handler(nil), Middleware(someone))
	r.Handle("GET /other", handler(&guarded{owner: "u2"}), Middleware(someone))

	// Without Middleware, or with an empty user ID, no policy runs, even one
	// that would allow "" (the owner here is "").
	testkit.WantProblem(t, serve(r, httptest.NewRequest("GET", "/bare", nil)), 401, "unauthenticated")
	testkit.WantProblem(t, serve(r, httptest.NewRequest("GET", "/empty", nil)), 401, "unauthenticated")
	if calls != 0 {
		t.Fatalf("policy ran %d times without a user", calls)
	}

	// A policy that panics on a typed-nil value fails closed: web answers
	// 500 and the handler goes no further.
	w := serve(r, httptest.NewRequest("GET", "/nil", nil))
	testkit.WantProblem(t, w, 500, "internal")

	// A refusal is 403 and nothing of the handler is written.
	w = serve(r, httptest.NewRequest("GET", "/other", nil))
	testkit.WantProblem(t, w, 403, "forbidden")

	// A state forged with an empty user is no user.
	req := httptest.NewRequest("GET", "/", nil)
	req = req.WithContext(withState(req, ""))
	if err := Allow(req, func(string, int) bool { return true }, 0); !errors.Is(err, errUnauthenticated) {
		t.Fatalf("empty state: %v", err)
	}
}

func TestMiddlewarePanicsOnNilDriver(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("no panic")
		}
	}()

	Middleware(nil)
}

func TestChallengeNamesInnerDriver(t *testing.T) {
	m := newManager(t, "cookie")
	j := &testBearer{}
	custom := driverFunc(func(*http.Request) (string, error) { return "", ErrNoUser })

	r := testkit.Router(t)
	r.Use(m.Middleware)
	r.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error { return Login(w, req, "u1") })

	// Each driver alone, and nested both ways: the inner driver decides.
	web := r.Group("/web", Middleware(testSession{}))
	web.Handle("GET /me", whoami, Required)
	web.Handle("GET /page", whoami, RequireLogin("/login"))
	web.Handle("GET /allow", func(w http.ResponseWriter, req *http.Request) error {
		return Allow(req, func(string, int) bool { return true }, 0)
	})
	allow := func(w http.ResponseWriter, req *http.Request) error {
		return Allow(req, func(string, int) bool { return true }, 0)
	}

	webAPI := web.Group("/api", Middleware(j))
	webAPI.Handle("GET /me", whoami, Required)
	webAPI.Handle("GET /allow", allow)
	r.Group("/api", Middleware(j)).Group("/web", Middleware(testSession{})).Handle("GET /me", whoami, Required)
	customGroup := r.Group("/custom", Middleware(custom))
	customGroup.Handle("GET /me", whoami, Required)
	customGroup.Handle("GET /allow", allow)
	r.Handle("GET /bare", whoami, Required)

	// get sends a GET with the raw Authorization value and returns the
	// status and every WWW-Authenticate value.
	get := func(path, auth string) (int, []string) {
		req := httptest.NewRequest("GET", path, nil)
		if auth != "" {
			req.Header["Authorization"] = []string{auth}
		}

		w := serve(r, req)

		return w.Code, w.Header().Values("WWW-Authenticate")
	}

	cases := []struct {
		name, path, auth string
		status           int
		want             []string
	}{
		// A constant: nothing from the request comes back.
		{"session", "/web/me", "", 401, []string{"Session"}},
		{"session, attacker scheme", "/web/me", `Session realm="evil", error="x"`, 401, []string{"Session"}},
		{"session, bearer sent", "/web/me", "Bearer x.y.z", 401, []string{"Session"}},
		// Nested: the inner driver's challenge only, never both.
		{"session then jwt", "/web/api/me", "", 401, []string{"Bearer"}},
		{"jwt then session", "/api/web/me", "Bearer x.y.z", 401, []string{"Session"}},
		// A custom driver and no Middleware name no scheme.
		{"custom driver", "/custom/me", "", 401, nil},
		{"no middleware", "/bare", "", 401, nil},
		// Not on RequireLogin's 303, and not on Allow's 401.
		{"RequireLogin", "/web/page", "", 303, nil},
		// Allow's 401 names the driver's scheme too.
		{"Allow without user", "/web/allow", "", 401, []string{"Session"}},
		{"Allow without user, jwt", "/web/api/allow", "", 401, []string{"Bearer"}},
		{"Allow with refused token", "/web/api/allow", "Bearer x.y.z", 401, []string{`Bearer error="invalid_token"`}},
		{"Allow, custom driver", "/custom/allow", "", 401, nil},
	}
	for _, c := range cases {
		status, got := get(c.path, c.auth)
		if status != c.status || !slices.Equal(got, c.want) {
			t.Errorf("%s: %d %q, want %d %q", c.name, status, got, c.status, c.want)
		}
	}

	// A logged-in request gets no challenge.
	w := serve(r, httptest.NewRequest("POST", "/login", nil))
	req := httptest.NewRequest("GET", "/web/me", nil)
	req.AddCookie(sessionCookie(w))

	w = serve(r, req)
	if w.Code != 200 || len(w.Header().Values("WWW-Authenticate")) != 0 {
		t.Fatalf("logged in: %d %q", w.Code, w.Header().Values("WWW-Authenticate"))
	}
}
