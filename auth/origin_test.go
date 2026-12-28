package auth_test

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"go.vel.build/velocity/auth"
	authsession "go.vel.build/velocity/auth/session"
	"go.vel.build/velocity/web"
)

// TestCrossOriginCheckKept checks session and auth do not weaken web's own
// cross-origin check.
func TestCrossOriginCheckKept(t *testing.T) {
	dir := t.TempDir()
	var logins atomic.Int64
	j := appJWT(t)

	r := newApp(t, appManager(t, "file", dir), j, io.Discard)
	r.Handle("POST /login2", func(w http.ResponseWriter, req *http.Request) error {
		logins.Add(1)
		return loginHandler(w, req)
	}, auth.Middleware(authsession.Driver))

	s := startServer(t, r)

	cookie := s.do("POST", "/login", "Sec-Fetch-Site", "same-origin").cookie(t)
	tok, _ := j.Issue("u2")
	before := records(t, dir)

	// A cross-site POST to login is refused before the session middleware:
	// no cookie set and no login run.
	resp := s.do("POST", "/login2", "Sec-Fetch-Site", "cross-site")
	resp.want(t, "cross-site login", http.StatusForbidden, "")
	if resp.sessionCookie() != "" || logins.Load() != 0 {
		t.Fatalf("cross-site login ran: Set-Cookie %q, logins %d", resp.sessionCookie(), logins.Load())
	}

	// So is one marked only by Origin.
	s.do("POST", "/login2", "Origin", "https://evil.example").want(t, "cross-origin login", http.StatusForbidden, "")

	// A cross-site POST to logout leaves the session alone.
	resp = s.do("POST", "/logout", "Cookie", cookie, "Sec-Fetch-Site", "cross-site")
	resp.want(t, "cross-site logout", http.StatusForbidden, "")
	if resp.sessionCookie() != "" {
		t.Fatalf("cross-site logout set %q", resp.sessionCookie())
	}

	s.do("GET", "/dash", "Cookie", cookie).want(t, "after cross-site logout", 200, "u1")
	if n := records(t, dir); n != before {
		t.Fatalf("records = %d, want %d", n, before)
	}

	// A cross-site GET, which Lax lets carry the cookie on a top-level
	// navigation, reads the login and changes nothing.
	resp = s.do("GET", "/dash", "Cookie", cookie, "Sec-Fetch-Site", "cross-site")
	resp.want(t, "cross-site GET", 200, "u1")
	if line := resp.sessionCookie(); line != "" {
		t.Fatalf("cross-site GET set %q", line)
	}

	// A same-origin POST to the API with only the cookie has no user, and a
	// cross-site one never reaches it.
	s.do("POST", "/api/me", "Cookie", cookie, "Sec-Fetch-Site", "same-origin").want(t, "API with cookie", 401, "")
	s.do("POST", "/api/me", "Cookie", cookie, "Sec-Fetch-Site", "cross-site").want(t, "API cross-site", http.StatusForbidden, "")

	// A non-browser client with a token and no fetch metadata still works.
	s.do("POST", "/api/me", "Authorization", "Bearer "+tok).want(t, "API with token", 200, "u2")
}

// TestJWTCrossOriginNeedsTrust shows how web's cross-origin check treats a
// browser frontend on another origin that calls the JWT group with
// a valid token: refused until its origin is trusted, and the trust then
// covers every route, the cookie routes too.
func TestJWTCrossOriginNeedsTrust(t *testing.T) {
	j := appJWT(t)
	tok, _ := j.Issue("u2")
	m := appManager(t, "file", t.TempDir())

	// Without a trusted origin, both browser signals are refused before
	// auth runs, token or not.
	plain := startServer(t, newApp(t, m, j, io.Discard))
	plain.do("POST", "/api/me", "Authorization", "Bearer "+tok, "Sec-Fetch-Site", "cross-site").want(t, "cross-site token POST", http.StatusForbidden, "")
	plain.do("POST", "/api/me", "Authorization", "Bearer "+tok, "Origin", "https://spa.example").want(t, "cross-origin token POST", http.StatusForbidden, "")

	// A GET is never checked.
	plain.do("GET", "/api/me", "Authorization", "Bearer "+tok, "Sec-Fetch-Site", "cross-site").want(t, "cross-site token GET", 200, "u2")

	// Trusting the frontend's origin (web.Origins, WebTrustedOrigins in an
	// app) lets its token through.
	trusted := newApp(t, m, j, io.Discard)
	trusted.Origins(web.Origins{Trusted: []string{"https://spa.example"}})

	s := startServer(t, trusted)
	s.do("POST", "/api/me", "Authorization", "Bearer "+tok, "Sec-Fetch-Site", "cross-site", "Origin", "https://spa.example").want(t, "trusted token POST", 200, "u2")
	s.do("POST", "/api/me", "Authorization", "Bearer "+tok, "Origin", "https://spa.example").want(t, "trusted token POST, Origin only", 200, "u2")

	// Another origin is still refused.
	s.do("POST", "/api/me", "Authorization", "Bearer "+tok, "Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example").want(t, "untrusted token POST", http.StatusForbidden, "")

	// The trust is not per group: the trusted origin also passes the check
	// on the cookie routes. A logout POST from it, with the cookie (which
	// SameSite=Lax sends only when that origin is same-site, such as a
	// sibling subdomain), reaches Logout.
	cookie := s.do("POST", "/login").cookie(t)
	resp := s.do("POST", "/logout", "Cookie", cookie, "Sec-Fetch-Site", "same-site", "Origin", "https://spa.example")
	resp.want(t, "trusted origin to logout", http.StatusSeeOther, "")
	if !strings.Contains(resp.sessionCookie(), "Max-Age=0") {
		t.Fatalf("trusted-origin logout did not run: %q", resp.sessionCookie())
	}
}

// TestCrossSiteReloginRefused relies on web's own cross-origin check: a
// cross-site logout-then-login neither deletes
// the record nor logs anyone in, and a same-origin one does both.
func TestCrossSiteReloginRefused(t *testing.T) {
	dir := t.TempDir()
	g := &gates{}
	s := startServer(t, gatedApp(t, appManager(t, "file", dir), appJWT(t), io.Discard, g))
	c := s.do("POST", "/login", "Sec-Fetch-Site", "same-origin").cookie(t)

	// Refused before the session middleware.
	r := s.do("POST", "/relogin", "Cookie", c, "Sec-Fetch-Site", "cross-site")
	r.want(t, "cross-site relogin", http.StatusForbidden, "")
	if len(r.Header.Values("Set-Cookie")) != 0 || len(r.Header.Values("WWW-Authenticate")) != 0 {
		t.Fatalf("cross-site relogin headers %v", r.Header)
	}

	s.do("GET", "/who", "Cookie", c).want(t, "after cross-site", http.StatusOK, "u1")
	if n := records(t, dir); n != 1 {
		t.Fatalf("records = %d, want 1", n)
	}

	// Same origin works.
	r = s.do("POST", "/relogin", "Cookie", c, "Sec-Fetch-Site", "same-origin")
	r.want(t, "same-origin relogin", http.StatusSeeOther, "")
	s.do("GET", "/who", "Cookie", r.cookie(t)).want(t, "new", http.StatusOK, "u2")
	s.do("GET", "/who", "Cookie", c).want(t, "old", http.StatusOK, "-")
}

// TestCrossSiteKeepsRenewed sends a cross-site logout, login and
// renew with the renewed cookie: web refuses each before the session
// middleware, so the session and its marker stay as they were.
func TestCrossSiteKeepsRenewed(t *testing.T) {
	a := diskSetup(t, sessionConfig("file", ""))
	c0 := a.do("POST", "/login").cookie(t)
	c1 := a.do("POST", "/renew", "Cookie", c0).cookie(t)
	before := a.files(t)

	// Each cross-site write is web's 403 and sets nothing.
	for _, p := range []string{"/logout", "/login", "/renew", "/relogin"} {
		r := a.do("POST", p, "Cookie", c1, "Sec-Fetch-Site", "cross-site")
		r.want(t, "cross-site "+p, http.StatusForbidden, "")
		if v := r.Header.Values("Set-Cookie"); len(v) != 0 {
			t.Fatalf("cross-site %s set %q", p, v)
		}
	}

	if after := a.files(t); !slices.Equal(before, after) {
		t.Fatalf("files changed: %v to %v", before, after)
	}

	a.do("GET", "/who", "Cookie", c1).want(t, "renewed", http.StatusOK, "u1")
}
