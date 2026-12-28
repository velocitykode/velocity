package auth_test

import (
	"io"
	"net/http"
	"testing"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/webtest"
)

// TestEvents checks LoggedIn, LoggedOut with the user it had, and
// TokenRejected for a refused Bearer token, never for no credentials or
// another scheme.
func TestEvents(t *testing.T) {
	r := newApp(t, appManager(t, "cookie", t.TempDir()), appJWT(t), io.Discard)

	var in testkit.Got[auth.LoggedIn]
	var out testkit.Got[auth.LoggedOut]
	var failed testkit.Got[auth.TokenRejected]
	stop := testkit.Events(t, in.Listener(), out.Listener(), failed.Listener())

	// A login and a logout in one browser.
	c := webtest.New(t, r)
	c.PostJSON("/login", nil).Status(http.StatusSeeOther)
	c.PostJSON("/logout", nil).Status(http.StatusSeeOther)

	// A bad token, no token and Basic credentials on the API.
	api := webtest.New(t, r)
	api.Bearer("not-a-jwt").Get("/api/me").Status(http.StatusUnauthorized)
	webtest.New(t, r).Get("/api/me").Status(http.StatusUnauthorized)
	webtest.New(t, r).Header("Authorization", "Basic dTpw").Get("/api/me").Status(http.StatusUnauthorized)
	stop()

	if got := in.List(); len(got) != 1 || got[0].UserID != "u1" {
		t.Fatalf("logins %+v", got)
	}

	if got := out.List(); len(got) != 1 || got[0].UserID != "u1" {
		t.Fatalf("logouts %+v", got)
	}

	if got := failed.List(); len(got) != 1 || got[0].Scheme != "Bearer" {
		t.Fatalf("failed %+v", got)
	}
}
