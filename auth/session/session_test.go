package session_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.vel.build/velocity/auth"
	authsession "go.vel.build/velocity/auth/session"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/session"
	_ "go.vel.build/velocity/session/cookie"
	"go.vel.build/velocity/web"
)

// app returns a router with the cookie session and the session driver, a
// login route and a route that answers the user.
func app(t *testing.T) http.Handler {
	t.Helper()

	keys, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	if err != nil {
		t.Fatal(err)
	}

	sessions, err := session.New(session.Config{Driver: "cookie", Idle: time.Hour, Absolute: time.Hour}, keys)
	if err != nil {
		t.Fatal(err)
	}

	logger, _ := log.NewWriter(log.DefaultConfig(), io.Discard)
	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	r.Use(sessions.Middleware, auth.Middleware(authsession.Driver))
	r.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error { return auth.Login(w, req, "u1") })
	r.Handle("GET /me", func(w http.ResponseWriter, req *http.Request) error {
		id, _ := auth.User(req)
		_, err := io.WriteString(w, id)

		return err
	}, auth.Required)

	return r
}

func TestDriver(t *testing.T) {
	h := app(t)

	// No login: 401 with the Session challenge.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/me", nil))
	if w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Session" {
		t.Fatalf("guest: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}

	// After login, the session's user.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/login", nil))
	req := httptest.NewRequest("GET", "/me", nil)
	for _, c := range w.Result().Cookies() {
		req.AddCookie(c)
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 || w.Body.String() != "u1" {
		t.Fatalf("logged in: %d %q", w.Code, w.Body)
	}
}

func TestDriverNoSession(t *testing.T) {
	// Without the session middleware the wiring is wrong, not a guest.
	if _, err := authsession.Driver.Authenticate(httptest.NewRequest("GET", "/", nil)); !errors.Is(err, auth.ErrNoSession) {
		t.Fatalf("err = %v, want ErrNoSession", err)
	}
}
