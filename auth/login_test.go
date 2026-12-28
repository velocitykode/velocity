package auth_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/auth"
	authsession "go.vel.build/velocity/auth/session"
	"go.vel.build/velocity/session"
)

// TestLoginLogoutFlow walks the browser flow on both drivers:
// anonymous visit, login, protected page, logout, then replay of each old
// cookie.
func TestLoginLogoutFlow(t *testing.T) {
	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			dir := t.TempDir()
			s := startServer(t, newApp(t, appManager(t, driver, dir), appJWT(t), io.Discard))

			// The app keeps something for the guest: a pre-login session.
			pre := s.do("POST", "/put").cookie(t)

			// A visit to a protected page is sent to the login page with
			// the intended URL in its own cookie; the session is untouched.
			r := s.do("GET", "/dash?tab=1", "Cookie", pre)
			r.want(t, "anonymous /dash", http.StatusSeeOther, "")
			if loc := r.Header.Get("Location"); loc != "/login" || r.sessionCookie() != "" {
				t.Fatalf("Location = %q, Set-Cookie %q; want /login and no session cookie", loc, r.Header.Values("Set-Cookie"))
			}

			// The pre-login cookie carries no user.
			s.do("GET", "/open", "Cookie", pre).want(t, "pre-login cookie", 200, "-")

			// Login answers with the intended URL and a new cookie.
			r = s.do("POST", "/login", "Cookie", pre+"; "+r.intended(t))
			r.want(t, "login", http.StatusSeeOther, "")
			if loc := r.Header.Get("Location"); loc != "/dash?tab=1" {
				t.Fatalf("Location after login = %q, want /dash?tab=1", loc)
			}

			post := r.cookie(t)
			if post == pre {
				t.Fatal("login kept the pre-login cookie")
			}

			// The new cookie opens the protected page.
			s.do("GET", "/dash", "Cookie", post).want(t, "logged-in /dash", 200, "u1")

			// The pre-login cookie still carries no user; with a store its
			// record is now a marker to the one live record.
			if driver == "file" {
				wantMovedTo(t, dir)
			}

			s.do("GET", "/dash", "Cookie", pre).want(t, "pre-login cookie after login", http.StatusSeeOther, "")

			// Logout deletes the cookie.
			r = s.do("POST", "/logout", "Cookie", post)
			r.want(t, "logout", http.StatusSeeOther, "")
			if line := r.sessionCookie(); !strings.HasPrefix(line, "__Host-session=;") || !strings.Contains(line, "Max-Age=0") {
				t.Fatalf("logout Set-Cookie = %q, want an expired cookie", line)
			}

			// Replay of the logged-in cookie: the file driver forgot it;
			// the cookie driver still honours it until Idle or Absolute,
			// as its doc says.
			r = s.do("GET", "/dash", "Cookie", post)
			switch driver {
			case "file":
				r.want(t, "replayed cookie, file driver", http.StatusSeeOther, "")
			case "cookie":
				r.want(t, "replayed cookie, cookie driver (documented limit)", 200, "u1")
			}
		})
	}
}

// TestCookieJarOverTLS checks a real cookie jar keeps and sends the
// __Host- cookie over TLS, and that logout empties it.
func TestCookieJarOverTLS(t *testing.T) {
	s := startServer(t, newApp(t, appManager(t, "cookie", ""), appJWT(t), io.Discard))

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}

	s.client.Jar = jar

	// Visit, log in, open the page, all through the jar.
	s.do("GET", "/dash").want(t, "anonymous", http.StatusSeeOther, "")
	s.do("POST", "/login").want(t, "login", http.StatusSeeOther, "")
	s.do("GET", "/dash").want(t, "jar /dash", 200, "u1")

	// Logout clears the jar's cookie.
	s.do("POST", "/logout").want(t, "logout", http.StatusSeeOther, "")
	u, _ := url.Parse(s.srv.URL)
	if c := jar.Cookies(u); len(c) != 0 {
		t.Fatalf("jar after logout = %v, want empty", c)
	}

	s.do("GET", "/dash").want(t, "after logout", http.StatusSeeOther, "")
}

// TestCookieHeaders checks the cookie's attributes and the caching
// headers on responses that set or read it.
func TestCookieHeaders(t *testing.T) {
	s := startServer(t, newApp(t, appManager(t, "file", t.TempDir()), appJWT(t), io.Discard))

	// The login cookie is __Host-, HttpOnly, Secure, Lax, Path=/, with no
	// Domain and no lifetime.
	r := s.do("POST", "/login")
	line := r.sessionCookie()
	for _, attr := range []string{"; Path=/", "; HttpOnly", "; Secure", "; SameSite=Lax"} {
		if !strings.Contains(line, attr) {
			t.Errorf("Set-Cookie %q lacks %q", line, attr)
		}
	}

	for _, attr := range []string{"Domain", "Max-Age", "Expires"} {
		if strings.Contains(line, attr) {
			t.Errorf("Set-Cookie %q has %s", line, attr)
		}
	}

	if cc := r.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("login Cache-Control = %q, want no-store", cc)
	}

	// A response to a request with the cookie varies on it, once.
	c := r.cookie(t)
	r = s.do("GET", "/dash", "Cookie", c)
	if v := r.Header.Values("Vary"); len(v) != 1 || v[0] != "Cookie" {
		t.Errorf("logged-in Vary = %q, want [Cookie]", v)
	}

	// The logout response, which deletes the cookie, is not stored.
	r = s.do("POST", "/logout", "Cookie", c)
	if cc := r.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("logout Cache-Control = %q, want no-store", cc)
	}

	// An anonymous read sets no cookie.
	if line := s.do("GET", "/open").sessionCookie(); line != "" {
		t.Errorf("anonymous /open set %q", line)
	}
}

// TestDriversSideBySide sends cookies and tokens to the browser and
// API groups of one router, alone and together.
func TestDriversSideBySide(t *testing.T) {
	sink := &logSink{}
	j := appJWT(t)
	s := startServer(t, newApp(t, appManager(t, "file", t.TempDir()), j, sink))

	cookie := s.do("POST", "/login").cookie(t)
	tok, err := j.Issue("u2")
	if err != nil {
		t.Fatal(err)
	}

	bearer := "Bearer " + tok
	sig := tok[strings.LastIndex(tok, ".")+1:]
	bad := "Bearer " + strings.TrimSuffix(tok, sig) + strings.Repeat("A", len(sig))

	cases := []struct {
		name, method, path string
		headers            []string
		status             int
		body               string
	}{
		{"cookie to API", "GET", "/api/me", []string{"Cookie", cookie}, 401, ""},
		{"cookie to API POST", "POST", "/api/me", []string{"Cookie", cookie}, 401, ""},
		{"token to API", "GET", "/api/me", []string{"Authorization", bearer}, 200, "u2"},
		{"token to browser", "GET", "/dash", []string{"Authorization", bearer}, http.StatusSeeOther, ""},
		{"token to open browser page", "GET", "/open", []string{"Authorization", bearer}, 200, "-"},
		{"cookie to browser", "GET", "/dash", []string{"Cookie", cookie}, 200, "u1"},
		{"both to API", "GET", "/api/me", []string{"Cookie", cookie, "Authorization", bearer}, 200, "u2"},
		{"both to browser", "GET", "/dash", []string{"Cookie", cookie, "Authorization", bearer}, 200, "u1"},
		{"cookie and bad token to API", "GET", "/api/me", []string{"Cookie", cookie, "Authorization", bad}, 401, ""},
		{"cookie and bad token to browser", "GET", "/dash", []string{"Cookie", cookie, "Authorization", bad}, 200, "u1"},
		{"cookie and Basic to API", "GET", "/api/me", []string{"Cookie", cookie, "Authorization", "Basic dTE6cA=="}, 401, ""},
		{"session cookie as bearer", "GET", "/api/me", []string{"Authorization", "Bearer " + strings.TrimPrefix(cookie, "__Host-session=")}, 401, ""},
		{"token as session cookie", "GET", "/dash", []string{"Cookie", "__Host-session=" + tok}, http.StatusSeeOther, ""},
	}

	for _, c := range cases {
		r := s.do(c.method, c.path, c.headers...)
		r.want(t, c.name, c.status, c.body)

		// A 401 names no user and no token, and challenges for Bearer.
		if c.status == 401 {
			if strings.Contains(r.body, "u1") || strings.Contains(r.body, "u2") || strings.Contains(r.body, sig) {
				t.Errorf("%s: problem body leaks %q", c.name, r.body)
			}

			if !strings.HasPrefix(r.Header.Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("%s: WWW-Authenticate = %q", c.name, r.Header.Get("WWW-Authenticate"))
			}
		}

		// An API call without a cookie gets none.
		if c.path == "/api/me" && !hasCookie(c.headers) && r.sessionCookie() != "" {
			t.Errorf("%s: API response set a session cookie", c.name)
		}
	}

	// No log line holds the token, its signature or the cookie value.
	logs := sink.String()
	for _, secret := range []string{tok, sig, strings.TrimPrefix(cookie, "__Host-session=")} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log holds a secret: %s", logs)
		}
	}
}

// TestGuestFloodWritesNoFiles sends 300 cookieless requests to a protected
// page on the file driver: none writes a session file, and login still goes
// where the last guest was going and deletes the intended cookie.
func TestGuestFloodWritesNoFiles(t *testing.T) {
	dir := t.TempDir()
	s := startServer(t, newApp(t, appManager(t, "file", dir), appJWT(t), io.Discard))

	// Flood the protected page.
	var c string
	for i := range 300 {
		r := s.do("GET", "/dash?n="+strconv.Itoa(i))
		r.want(t, "guest", http.StatusSeeOther, "")
		c = r.intended(t)
	}

	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("session folder holds %d entries, %v; want none", len(entries), err)
	}

	// Log in with the last intended cookie.
	r := s.do("POST", "/login", "Cookie", c)
	if loc := r.Header.Get("Location"); loc != "/dash?n=299" {
		t.Fatalf("Location after login = %q, want /dash?n=299", loc)
	}

	cleared := "__Host-intended=; Path=/; Max-Age=0; HttpOnly; Secure; SameSite=Lax"
	if !slices.Contains(r.Header.Values("Set-Cookie"), cleared) {
		t.Fatalf("Set-Cookie %q, want the intended cookie deleted", r.Header.Values("Set-Cookie"))
	}
}

// TestIntendedFromRawTargets sends raw request targets to protected pages, logs in,
// and checks where Intended sends the browser.
func TestIntendedFromRawTargets(t *testing.T) {
	s := startServer(t, newApp(t, appManager(t, "cookie", ""), appJWT(t), io.Discard))

	cases := []struct {
		method, target string
		// next is where login then sends the browser.
		next string
	}{
		{"GET", "/dash", "/dash"},
		{"GET", "/dash?tab=2&x=%2F%2Fevil.com", "/dash?tab=2&x=%2F%2Fevil.com"},
		{"GET", "/dash?next=//evil.com", "/dash?next=//evil.com"},
		{"HEAD", "/dash?h=1", "/dash?h=1"},
		{"POST", "/dash", "/home"},
		{"GET", "/files/a/b", "/files/a/b"},
		{"GET", "/files/%2F%2Fevil.com", "/files/%2F%2Fevil.com"},
		{"GET", "/files/%5Cevil.com", "/home"},
		{"GET", "/files/%5C%5Cevil.com", "/home"},
		{"GET", "/files/%09evil", "/home"},
		// A7: the query is checked as written only; the encoded CR LF
		// stays three literal bytes each in the Location, so no header
		// is injected.
		{"GET", "/files/x?%0d%0aSet-Cookie:a=b", "/files/x?%0d%0aSet-Cookie:a=b"},
		{"GET", "/files/" + strings.Repeat("a", 1024), "/home"},
		// Absolute form: the host in the target is dropped, the path kept.
		{"GET", "https://evil.com/dash?a=1", "/dash?a=1"},
	}

	for _, c := range cases {
		r := s.raw(c.method, c.target)
		if r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/login" {
			t.Fatalf("%s %s: %d to %q, want 303 to /login (%s)", c.method, c.target, r.StatusCode, r.Header.Get("Location"), r.body)
		}

		var headers []string
		if p := r.intendedPair(); p != "" {
			headers = []string{"Cookie", p}
		}

		r = s.do("POST", "/login", headers...)
		if loc := r.Header.Get("Location"); loc != c.next {
			t.Errorf("%s %s: login sends to %q, want %q", c.method, c.target, loc, c.next)
		}
	}

	// Paths ServeMux cleans are redirected before the group's middleware
	// runs, so RequireLogin never stores them and no cookie is set.
	for _, target := range []string{"//evil.com/dash", "/dash/../dash", "/./dash", "///evil.com"} {
		r := s.raw("GET", target)
		if r.StatusCode != http.StatusMovedPermanently && r.StatusCode != http.StatusTemporaryRedirect {
			t.Fatalf("GET %s: status %d, want a cleaning redirect", target, r.StatusCode)
		}

		if loc := r.Header.Get("Location"); strings.HasPrefix(loc, "//") || strings.Contains(loc, "\\") {
			t.Fatalf("GET %s: Location %q leaves the site", target, loc)
		}

		if lines := r.Header.Values("Set-Cookie"); len(lines) != 0 {
			t.Fatalf("GET %s: cleaning redirect set %q", target, lines)
		}
	}
}

// TestMiddlewareOrderFailsClosed checks each ordering mistake an app can make
// fails closed.
func TestMiddlewareOrderFailsClosed(t *testing.T) {
	t.Run("auth before session", func(t *testing.T) {
		m := appManager(t, "cookie", "")
		cookie := startServer(t, newApp(t, m, appJWT(t), io.Discard)).do("POST", "/login").cookie(t)

		// auth.Middleware runs before the session is loaded: every request
		// is a 500 that names nothing, never a user.
		sink := &logSink{}
		r := appRouter(t, sink)
		r.Use(auth.Middleware(authsession.Driver), m.Middleware)
		r.Handle("GET /dash", whoHandler, auth.Required)
		s := startServer(t, r)

		resp := s.do("GET", "/dash", "Cookie", cookie)
		resp.want(t, "auth before session", 500, "")
		if strings.Contains(resp.body, "u1") || strings.Contains(resp.body, "session") {
			t.Fatalf("500 body leaks: %s", resp.body)
		}

		if !strings.Contains(sink.String(), "auth: no session; run the session middleware first") {
			t.Fatalf("log lacks the wiring error: %s", sink.String())
		}
	})

	t.Run("RequireLogin without auth.Middleware", func(t *testing.T) {
		m := appManager(t, "cookie", "")
		cookie := startServer(t, newApp(t, m, appJWT(t), io.Discard)).do("POST", "/login").cookie(t)

		// Without auth.Middleware no user is ever seen: a logged-in cookie
		// is still sent to the login page, and Required answers 401.
		r := appRouter(t, io.Discard)
		r.Use(m.Middleware)
		r.Handle("GET /dash", whoHandler, auth.RequireLogin("/login"))
		r.Handle("GET /api", whoHandler, auth.Required)
		s := startServer(t, r)

		s.do("GET", "/dash", "Cookie", cookie).want(t, "RequireLogin alone", http.StatusSeeOther, "")
		s.do("GET", "/api", "Cookie", cookie).want(t, "Required alone", 401, "")
	})

	t.Run("RequireLogin without session", func(t *testing.T) {
		// RequireLogin with no session middleware fails the request.
		r := appRouter(t, io.Discard)
		r.Handle("GET /dash", whoHandler, auth.Middleware(appJWT(t)), auth.RequireLogin("/login"))

		startServer(t, r).do("GET", "/dash").want(t, "RequireLogin without session", 500, "")
	})

	t.Run("session on global and group", func(t *testing.T) {
		// The session middleware three times saves once: one Set-Cookie.
		m := appManager(t, "file", t.TempDir())
		r := appRouter(t, io.Discard)
		r.Use(m.Middleware)
		g := r.Group("", m.Middleware, auth.Middleware(authsession.Driver))
		g.Handle("POST /login", loginHandler)
		g.Handle("GET /dash", whoHandler, m.Middleware, auth.RequireLogin("/login"))
		s := startServer(t, r)

		resp := s.do("POST", "/login")
		if n := len(resp.Header.Values("Set-Cookie")); n != 1 {
			t.Fatalf("Set-Cookie lines = %d, want 1: %q", n, resp.Header.Values("Set-Cookie"))
		}

		s.do("GET", "/dash", "Cookie", resp.cookie(t)).want(t, "repeated session middleware", 200, "u1")
	})

	t.Run("global session auth, JWT group", func(t *testing.T) {
		// A JWT group under a global session auth: the inner driver
		// decides, so the cookie alone is no user there.
		m := appManager(t, "cookie", "")
		r := appRouter(t, io.Discard)
		r.Use(m.Middleware, auth.Middleware(authsession.Driver))
		r.Handle("POST /login", loginHandler)
		r.Group("/api", auth.Middleware(appJWT(t)), auth.Required).Handle("GET /me", whoHandler)
		s := startServer(t, r)

		cookie := s.do("POST", "/login").cookie(t)
		s.do("GET", "/api/me", "Cookie", cookie).want(t, "cookie to inner JWT", 401, "")
	})

	t.Run("global JWT auth, session group", func(t *testing.T) {
		// The reverse: a bearer token is no user in the session group.
		m := appManager(t, "cookie", "")
		j := appJWT(t)
		tok, _ := j.Issue("u2")
		r := appRouter(t, io.Discard)
		r.Use(m.Middleware, auth.Middleware(j))
		r.Group("", auth.Middleware(authsession.Driver)).Handle("GET /dash", whoHandler, auth.RequireLogin("/login"))

		startServer(t, r).do("GET", "/dash", "Authorization", "Bearer "+tok).want(t, "token to inner session", http.StatusSeeOther, "")
	})
}

// failStore is a Store whose Save fails, on demand, with an error that
// names a secret.
type failStore struct {
	mu      sync.Mutex
	data    map[string][]byte
	version map[string]uint64
	fail    atomic.Bool
}

// Load returns the data for id and its version.
func (f *failStore) Load(_ context.Context, id string) ([]byte, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	b, ok := f.data[id]
	if !ok {
		return nil, 0, session.ErrNotFound
	}

	return b, f.version[id], nil
}

// Save stores data over version, or fails when fail is set.
func (f *failStore) Save(_ context.Context, id string, data []byte, version uint64, _ time.Time) (uint64, error) {
	if f.fail.Load() {
		return 0, errors.New("store down: STORE-SECRET")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.version[id] != version {
		return 0, session.ErrConflict
	}

	if f.version == nil {
		f.version = map[string]uint64{}
	}

	f.data[id] = data
	f.version[id] = version + 1

	return version + 1, nil
}

// Delete removes id if its version is still version, or any for 0.
func (f *failStore) Delete(_ context.Context, id string, version uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if version != 0 && f.version[id] != version {
		return session.ErrConflict
	}

	delete(f.data, id)
	delete(f.version, id)

	return nil
}

// TestLoginSaveFailure checks a login whose save fails answers a bare 500:
// no cookie, no Location, no handler header, nothing secret in the body.
func TestLoginSaveFailure(t *testing.T) {
	store := &failStore{data: map[string][]byte{}}
	m, err := session.NewStore(sessionConfig("file", ""), appKeys(t), store)
	if err != nil {
		t.Fatal(err)
	}

	sink := &logSink{}
	r := appRouter(t, sink)
	r.Use(m.Middleware)
	g := r.Group("", auth.Middleware(authsession.Driver))
	g.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error {
		w.Header().Set("X-User", "u1")
		return loginHandler(w, req)
	})
	g.Handle("GET /dash", whoHandler, auth.RequireLogin("/login"))
	s := startServer(t, r)

	// Log in once while the store works.
	cookie := s.do("POST", "/login").cookie(t)

	// Then fail the store and log in again.
	store.fail.Store(true)
	resp := s.do("POST", "/login", "Cookie", cookie)
	resp.want(t, "login with a failing store", 500, "")

	for _, h := range []string{"Location", "Set-Cookie", "X-User", "Vary"} {
		if v := resp.Header.Values(h); len(v) != 0 {
			t.Errorf("500 has %s: %q", h, v)
		}
	}

	if strings.Contains(resp.body, "STORE-SECRET") || strings.Contains(resp.body, "u1") {
		t.Errorf("500 body leaks: %s", resp.body)
	}

	if strings.Contains(sink.String(), strings.TrimPrefix(cookie, "__Host-session=")) {
		t.Errorf("log holds the cookie value: %s", sink.String())
	}

	// The old session still works once the store is back.
	store.fail.Store(false)
	s.do("GET", "/dash", "Cookie", cookie).want(t, "old session after failed login", 200, "u1")
}

// TestConcurrentOneCookie runs logins, logouts and reads on one
// cookie at once, on both drivers, for the race detector. Reads, token calls
// and logouts never answer 500, and token calls always see their user. On the
// file driver a login that loses a race may answer 500 (concurrent changes
// keep the 500), with no ID in its body or the log, and no record is left
// that no answer's cookie names.
func TestConcurrentOneCookie(t *testing.T) {
	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			j := appJWT(t)
			dir := t.TempDir()
			sink := &logSink{}
			s := startServer(t, newApp(t, appManager(t, driver, dir), j, sink))
			cookie := s.do("POST", "/login").cookie(t)
			tok, _ := j.Issue("u2")

			// Send 60 requests at once, four kinds, keeping each answer.
			var wg sync.WaitGroup
			resps := make([]appResponse, 60)
			for i := range resps {
				wg.Go(func() {
					switch i % 4 {
					case 0:
						resps[i] = s.do("POST", "/login", "Cookie", cookie)
					case 1:
						resps[i] = s.do("POST", "/logout", "Cookie", cookie)
					case 2:
						resps[i] = s.do("GET", "/dash", "Cookie", cookie)
					case 3:
						resps[i] = s.do("GET", "/api/me", "Cookie", cookie, "Authorization", "Bearer "+tok)
					}
				})
			}

			wg.Wait()

			// Check each answer by kind.
			logins500 := 0
			for i, r := range resps {
				switch {
				case i%4 == 3 && (r.StatusCode != http.StatusOK || r.body != "u2"):
					t.Errorf("token call %d: %d %q", i, r.StatusCode, r.body)
				case r.StatusCode < 500:
				case i%4 == 0 && driver == "file":
					refused(t, "racing login", r)
					logins500++
				default:
					t.Errorf("request %d (kind %d): %d %q", i, i%4, r.StatusCode, r.body)
				}
			}

			t.Logf("%s: %d racing logins answered 500", driver, logins500)

			// Nothing names an ID, and no record is orphaned: each live one
			// belongs to an answer that set a live cookie. A login or a read
			// that runs after a logout starts its own session, so there can
			// be more than one.
			clean(t, sink.String(), cookie)
			if driver == "file" {
				set := 0
				for _, r := range resps {
					if line := r.sessionCookie(); line != "" && !strings.Contains(line, "Max-Age=0") {
						set++
					}
				}

				if n := records(t, dir); n > set {
					t.Fatalf("%d live records left, more than the %d live cookies sent", n, set)
				}
			}
		})
	}
}

// TestConcurrentLoginsOneWins sends two logins at once on one pre-login cookie:
// exactly one wins, the other is a clean 500, and neither leaves a second
// live session.
func TestConcurrentLoginsOneWins(t *testing.T) {
	s, dir, sink, g := gatedSetup(t)

	// Get a pre-login session and the intended URL.
	p := s.guest(t, "/dash?tab=1")

	// Hold both logins after their session loaded, then let them go.
	h := []string{"Cookie", p, "X-Gate", "two"}
	wait := s.spawn(call{"POST", "/login", h}, call{"POST", "/login", h})
	g.arrived(t, "two", 2)
	g.open("two")
	resps := wait()

	// One 303 to the intended URL, one refused.
	win, lose := resps[0], resps[1]
	if win.StatusCode != http.StatusSeeOther {
		win, lose = lose, win
	}

	win.want(t, "winner", http.StatusSeeOther, "")
	if loc := win.Header.Get("Location"); loc != "/dash?tab=1" {
		t.Fatalf("winner Location %q, want /dash?tab=1", loc)
	}

	refused(t, "loser", lose)

	// One live session: the winner's. The pre-login cookie is dead.
	n := win.cookie(t)
	s.do("GET", "/who", "Cookie", n).want(t, "winner cookie", http.StatusOK, "u1")
	s.do("GET", "/who", "Cookie", p).want(t, "pre-login cookie", http.StatusOK, "-")
	// One live record, and the pre-login ID is a marker to it: the loser
	// left no record and no marker of its own.
	wantMovedTo(t, dir)

	clean(t, sink.String(), p, n)
}

// TestConcurrentGuestsWriteNothing sends two protected GETs at once on one
// pre-login session: neither writes the session, so both answer 303, each
// with its own intended cookie.
func TestConcurrentGuestsWriteNothing(t *testing.T) {
	s, _, _, g := gatedSetup(t)
	p := s.do("POST", "/put").cookie(t)

	// Hold both after their session loaded, then let them go.
	wait := s.spawn(
		call{"GET", "/files/a", []string{"Cookie", p, "X-Gate", "i"}},
		call{"GET", "/files/b", []string{"Cookie", p, "X-Gate", "i"}},
	)
	g.arrived(t, "i", 2)
	g.open("i")

	// Both answer 303 with their own URL, and leave the session alone.
	for i, r := range wait() {
		r.want(t, "guest redirect", http.StatusSeeOther, "")
		if r.sessionCookie() != "" {
			t.Fatalf("redirect %d set a session cookie", i)
		}

		want := []string{"/files/a", "/files/b"}[i]
		if loc := s.do("POST", "/login", "Cookie", r.intended(t)).Header.Get("Location"); loc != want {
			t.Fatalf("Location %q, want %q", loc, want)
		}
	}
}

// TestConcurrentTouchesDropQuietly sends two reads at once that both push the
// idle clock: one saves, the other's stale touch is dropped, and both
// answer 200.
func TestConcurrentTouchesDropQuietly(t *testing.T) {
	s, dir, sink, g := gatedSetup(t)
	c := s.do("POST", "/login").cookie(t)
	ageSeen(t, dir, 2*time.Minute)

	h := []string{"Cookie", c, "X-Gate", "t"}
	wait := s.spawn(call{"GET", "/who", h}, call{"GET", "/who", h})
	g.arrived(t, "t", 2)
	g.open("t")

	set := 0
	for _, r := range wait() {
		r.want(t, "touch", http.StatusOK, "u1")
		if r.sessionCookie() != "" {
			set++
		}
	}

	if set != 1 {
		t.Fatalf("%d touches set a cookie, want 1", set)
	}

	if strings.Contains(sink.String(), "request failed") {
		t.Fatalf("a dropped touch was logged as a failure:\n%s", sink.String())
	}
}

// TestLoginAfterStoreFailure fails a login on a folder it cannot
// write, then retries it: the failure leaks nothing and keeps the
// pre-login session, and the retry logs in and goes to the intended URL.
func TestLoginAfterStoreFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}

	s, dir, sink, _ := gatedSetup(t)
	p := s.guest(t, "/dash?x=1")

	// Make the folder read-only and log in.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	refused(t, "login on a read-only folder", s.do("POST", "/login", "Cookie", p))
	if n := records(t, dir); n != 1 {
		t.Fatalf("records = %d after the failed login, want 1", n)
	}

	clean(t, sink.String(), p)
	if strings.Contains(sink.String(), dir) {
		t.Fatalf("log holds the folder path:\n%s", sink.String())
	}

	// Fix the folder and retry with the same cookie.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	r := s.do("POST", "/login", "Cookie", p)
	r.want(t, "retry", http.StatusSeeOther, "")
	if loc := r.Header.Get("Location"); loc != "/dash?x=1" {
		t.Fatalf("Location %q, want /dash?x=1", loc)
	}

	s.do("GET", "/who", "Cookie", r.cookie(t)).want(t, "new cookie", http.StatusOK, "u1")
	s.do("GET", "/who", "Cookie", p).want(t, "pre-login cookie", http.StatusOK, "-")
}

// TestChallengeOnEveryAnswer checks WWW-Authenticate on every kind of
// answer: Session on session-driver 401s only, Bearer on JWT 401s only, one
// value each, and none on a 303 or a 200.
func TestChallengeOnEveryAnswer(t *testing.T) {
	s, _, _, _ := gatedSetup(t)
	c := s.do("POST", "/login").cookie(t)
	tok, err := appJWT(t).Issue("u9")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, method, path string
		headers            []string
		status             int
		challenge          string
	}{
		{"session 401", "GET", "/req", nil, 401, "Session"},
		{"session 401 with a Bearer token", "GET", "/req", []string{"Authorization", "Bearer x.y.z"}, 401, "Session"},
		{"session 401 with a valid token", "GET", "/req", []string{"Authorization", "Bearer " + tok}, 401, "Session"},
		{"session 401 with a bad cookie", "GET", "/req", []string{"Cookie", "__Host-session=bad"}, 401, "Session"},
		{"session 200", "GET", "/req", []string{"Cookie", c}, 200, ""},
		{"jwt 401", "GET", "/api/me", nil, 401, "Bearer"},
		{"jwt 401 with the cookie", "GET", "/api/me", []string{"Cookie", c}, 401, "Bearer"},
		{"jwt 401 bad token", "GET", "/api/me", []string{"Authorization", "Bearer x.y.z"}, 401, `Bearer error="invalid_token"`},
		{"jwt 200", "GET", "/api/me", []string{"Authorization", "Bearer " + tok}, 200, ""},
		{"jwt inside session group 401", "GET", "/mixed", []string{"Cookie", c}, 401, "Bearer"},
		{"303 to login", "GET", "/dash", nil, 303, ""},
		{"logout 303", "POST", "/logout", []string{"Cookie", c}, 303, ""},
		{"open 200", "GET", "/who", nil, 200, ""},
	}

	for _, tc := range cases {
		r := s.do(tc.method, tc.path, tc.headers...)
		got := r.Header.Values("WWW-Authenticate")
		switch {
		case r.StatusCode != tc.status:
			t.Errorf("%s: status %d, want %d", tc.name, r.StatusCode, tc.status)
		case tc.challenge == "" && len(got) != 0:
			t.Errorf("%s: WWW-Authenticate %q, want none", tc.name, got)
		case tc.challenge != "" && (len(got) != 1 || got[0] != tc.challenge):
			t.Errorf("%s: WWW-Authenticate %q, want [%q]", tc.name, got, tc.challenge)
		}
	}
}
