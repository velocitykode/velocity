package auth

import (
	"bufio"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/session"
	_ "go.vel.build/velocity/session/cookie"
	_ "go.vel.build/velocity/session/file"
	"go.vel.build/velocity/web"
)

// newManager returns a session manager on driver, cookie or file.
func newManager(t *testing.T, driver string) *session.Manager {
	t.Helper()

	keys, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	if err != nil {
		t.Fatal(err)
	}

	m, err := session.New(session.Config{Driver: driver, Dir: t.TempDir(), Idle: 30 * time.Minute, Absolute: 8 * time.Hour}, keys)
	if err != nil {
		t.Fatal(err)
	}

	return m
}

// browserApp returns the routes of a small app with a login flow.
func browserApp(t *testing.T, m *session.Manager) *web.Router {
	r := testkit.Router(t)
	r.Use(m.Middleware, Middleware(testSession{}))

	r.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error {
		if err := Login(w, req, req.FormValue("user")); err != nil {
			return err
		}

		http.Redirect(w, req, Intended(req, "/home"), http.StatusSeeOther)

		return nil
	})

	r.Handle("POST /logout", func(w http.ResponseWriter, req *http.Request) error {
		if err := Logout(w, req); err != nil {
			return err
		}

		http.Redirect(w, req, "/", http.StatusSeeOther)

		return nil
	})

	r.Handle("PUT /cart", func(w http.ResponseWriter, req *http.Request) error {
		session.From(req).Put("cart", "tea")
		return nil
	})

	r.Handle("GET /dashboard", whoami, RequireLogin("/login"))
	r.Handle("POST /dashboard", whoami, RequireLogin("/login"))
	r.Handle("GET /api/me", whoami, Required)

	return r
}

// browser is a client with a cookie jar that does not follow redirects.
type browser struct {
	t   *testing.T
	srv *httptest.Server
	c   *http.Client
}

// newBrowser starts h on a TLS server at 127.0.0.1, stopped when the test
// ends, and returns a client for it.
func newBrowser(t *testing.T, h http.Handler) *browser {
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)

	// Copy the server's client: it is shared, and the jar is this
	// browser's own.
	jar, _ := cookiejar.New(nil)
	c := new(*srv.Client())
	c.Jar = jar
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return &browser{t: t, srv: srv, c: c}
}

// do sends a request and returns the status, the Location and the body.
func (b *browser) do(method, path, form string) (int, string, string) {
	b.t.Helper()

	req, _ := http.NewRequest(method, b.srv.URL+path, strings.NewReader(form))
	if form != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	return b.send(b.c, req)
}

// send sends req with c and returns the status, the Location and the body.
func (b *browser) send(c *http.Client, req *http.Request) (int, string, string) {
	b.t.Helper()

	resp, err := c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	return resp.StatusCode, resp.Header.Get("Location"), string(body)
}

// cookie returns the session cookie the jar holds.
func (b *browser) cookie() string {
	u, _ := url.Parse(b.srv.URL)
	for _, c := range b.c.Jar.Cookies(u) {
		if c.Name == "__Host-session" {
			return c.Value
		}
	}

	return ""
}

// with sends a GET to path with only the given session cookie.
func (b *browser) with(cookie, path string) int {
	b.t.Helper()

	req, _ := http.NewRequest("GET", b.srv.URL+path, nil)
	req.AddCookie(&http.Cookie{Name: "__Host-session", Value: cookie})

	c := *b.c
	c.Jar = nil
	status, _, _ := b.send(&c, req)

	return status
}

func TestLoginFlow(t *testing.T) {
	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			b := newBrowser(t, browserApp(t, newManager(t, driver)))

			// A guest is sent to the login page, and the URL is kept in
			// its own cookie, not in the Location or a session.
			status, loc, _ := b.do("GET", "/dashboard?tab=1", "")
			if status != 303 || loc != "/login" {
				t.Fatalf("guest: %d %q", status, loc)
			}

			if c := b.cookie(); c != "" {
				t.Fatalf("RequireLogin made a session %q", c)
			}

			// The app keeps a cart for the guest: a pre-login session.
			b.do("PUT", "/cart", "")
			before := b.cookie()
			if before == "" {
				t.Fatal("no session cookie after the cart")
			}

			// Login goes back to the kept URL, under a new cookie.
			status, loc, _ = b.do("POST", "/login", "user=u1")
			if status != 303 || loc != "/dashboard?tab=1" {
				t.Fatalf("login: %d %q", status, loc)
			}

			loggedIn := b.cookie()
			if loggedIn == before {
				t.Fatal("cookie unchanged at login")
			}

			if status, _, body := b.do("GET", "/dashboard", ""); status != 200 || body != "u1" {
				t.Fatalf("dashboard: %d %q", status, body)
			}

			// The cookie from before login never holds the user
			// (session fixation).
			if status := b.with(before, "/api/me"); status != 401 {
				t.Fatalf("pre-login cookie: %d", status)
			}

			// The kept URL is used once.
			if _, loc, _ := b.do("POST", "/login", "user=u1"); loc != "/home" {
				t.Fatalf("second login went to %q", loc)
			}

			loggedIn = b.cookie()

			// Logout ends the user for this browser.
			if status, loc, _ := b.do("POST", "/logout", ""); status != 303 || loc != "/" {
				t.Fatalf("logout: %d %q", status, loc)
			}

			if status, _, _ := b.do("GET", "/api/me", ""); status != 401 {
				t.Fatalf("after logout: %d", status)
			}

			// A copied logged-in cookie: the file driver deleted the
			// record, so it is dead. The cookie driver keeps no server
			// state, so the copy lives until Idle or Absolute; that is
			// the cookie driver's known limit, checked here so a change
			// is seen.
			want := map[string]int{"file": 401, "cookie": 200}[driver]
			if status := b.with(loggedIn, "/api/me"); status != want {
				t.Fatalf("copied cookie after logout: %d, want %d", status, want)
			}
		})
	}
}

func TestRequireLoginKeepsReadsOnly(t *testing.T) {
	b := newBrowser(t, browserApp(t, newManager(t, "cookie")))

	// A POST is sent to log in, but not kept: replaying it as a GET could
	// act twice.
	if status, loc, _ := b.do("POST", "/dashboard", "x=1"); status != 303 || loc != "/login" {
		t.Fatalf("POST: %d %q", status, loc)
	}

	if _, loc, _ := b.do("POST", "/login", "user=u1"); loc != "/home" {
		t.Fatalf("login went to %q", loc)
	}
}

func TestRequireLoginKeepsQueryAsWritten(t *testing.T) {
	// The query is not decoded: a bare "%" and an encoded backslash are
	// kept, as a browser never reads the query as a host.
	for _, q := range []string{"?q=100%", "?next=%5C%5Cevil.test", "?u=%2F%2Fevil.test"} {
		b := newBrowser(t, browserApp(t, newManager(t, "cookie")))
		if status, _, _ := b.do("GET", "/dashboard"+q, ""); status != 303 {
			t.Fatalf("%s: status %d", q, status)
		}

		if _, loc, _ := b.do("POST", "/login", "user=u1"); loc != "/dashboard"+q {
			t.Fatalf("%s: login went to %q", q, loc)
		}
	}
}

func TestRequireLoginLetsUserThrough(t *testing.T) {
	b := newBrowser(t, browserApp(t, newManager(t, "file")))
	b.do("POST", "/login", "user=u7")

	if status, _, body := b.do("GET", "/dashboard", ""); status != 200 || body != "u7" {
		t.Fatalf("%d %q", status, body)
	}
}

// chain runs h behind the session and auth middleware on req, sending
// cookie, and returns the response.
func chain(m *session.Manager, h web.Handler, req *http.Request, cookie *http.Cookie) (*httptest.ResponseRecorder, error) {
	if cookie != nil {
		req.AddCookie(cookie)
	}

	w := httptest.NewRecorder()
	err := m.Middleware(Middleware(testSession{})(h))(w, req)

	return w, err
}

// sessionCookie returns the session cookie w sets, or nil.
func sessionCookie(w *httptest.ResponseRecorder) *http.Cookie { return cookieOf(w, "__Host-session") }

// cookieOf returns the cookie called name that w sets, or nil.
func cookieOf(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}

	return nil
}

func TestRequireLoginWhatItKeeps(t *testing.T) {
	m := newManager(t, "cookie")
	guard := RequireLogin("/login")(whoami)

	// intended returns what Intended gives after a guest asks for target.
	intended := func(t *testing.T, req *http.Request) string {
		t.Helper()

		w, err := chain(m, guard, req, nil)
		if err != nil || w.Code != 303 || w.Header().Get("Location") != "/login" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("guard: %d %v %v", w.Code, err, w.Header())
		}

		if sessionCookie(w) != nil {
			t.Fatal("guard wrote a session")
		}

		var got string
		_, err = chain(m, func(w http.ResponseWriter, r *http.Request) error {
			got = Intended(r, "/home")
			return nil
		}, httptest.NewRequest("GET", "/x", nil), cookieOf(w, intendedCookie))
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	long := "/" + strings.Repeat("a", maxIntended-1)
	cases := []struct {
		name string
		req  *http.Request
		want string
	}{
		{"path and query", httptest.NewRequest("GET", "/a/b?c=d&e=f%20g", nil), "/a/b?c=d&e=f%20g"},
		{"head", httptest.NewRequest("HEAD", "/a", nil), "/a"},
		{"post", httptest.NewRequest("POST", "/a", nil), "/home"},
		{"delete", httptest.NewRequest("DELETE", "/a", nil), "/home"},
		// A request line of "//evil.test/x" is a path to Go, but a
		// scheme-relative URL to a browser.
		{"scheme-relative", httptest.NewRequest("GET", "//evil.test/x", nil), "/home"},
		// An absolute-form request line keeps only the path.
		{"absolute form", httptest.NewRequest("GET", "http://evil.test/x?y=1", nil), "/x?y=1"},
		{"encoded slashes", httptest.NewRequest("GET", "/%2F%2Fevil.test", nil), "/home"},
		{"encoded backslash", httptest.NewRequest("GET", "/%5Cevil.test", nil), "/home"},
		{"encoded newline", httptest.NewRequest("GET", "/a%0D%0ASet-Cookie:x=1", nil), "/home"},
		{"at maxIntended", httptest.NewRequest("GET", long, nil), long},
		{"over maxIntended", httptest.NewRequest("GET", long+"a", nil), "/home"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := intended(t, c.req); got != c.want {
				t.Fatalf("Intended = %q, want %q", got, c.want)
			}
		})
	}
}

// TestRequireLoginKeepsVisits sends the headers browsers send and checks that
// only a visit to a page is kept, and that any other request sets no cookie.
func TestRequireLoginKeepsVisits(t *testing.T) {
	m := newManager(t, "cookie")
	guard := RequireLogin("/login")(whoami)

	// The Accept headers of a page load, the page client and an image.
	const (
		html    = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
		inertia = "text/html, application/xhtml+xml"
		image   = "image/avif,image/webp,image/*,*/*;q=0.8"
	)

	cases := []struct {
		name    string
		headers []string
		keep    bool
	}{
		// Browsers that say what a request is for.
		{"page", []string{"Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document", "Accept", html}, true},
		{"page rendered ahead", []string{"Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document", "Sec-Purpose", "prefetch;prerender", "Accept", html}, true},
		{"page prefetched", []string{"Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document", "Sec-Purpose", "prefetch", "Accept", html}, false},
		{"prefetch link", []string{"Sec-Fetch-Mode", "no-cors", "Sec-Fetch-Dest", "empty", "Sec-Purpose", "prefetch", "Accept", "*/*"}, false},
		{"frame", []string{"Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "iframe", "Accept", html}, false},
		{"stream", []string{"Sec-Fetch-Mode", "cors", "Sec-Fetch-Dest", "empty", "Accept", "text/event-stream"}, false},
		{"fetch", []string{"Sec-Fetch-Mode", "cors", "Sec-Fetch-Dest", "empty", "Accept", "*/*"}, false},
		{"fetch for JSON", []string{"Sec-Fetch-Mode", "cors", "Sec-Fetch-Dest", "empty", "Accept", "application/json"}, false},
		{"image", []string{"Sec-Fetch-Mode", "no-cors", "Sec-Fetch-Dest", "image", "Accept", image}, false},
		{"script", []string{"Sec-Fetch-Mode", "no-cors", "Sec-Fetch-Dest", "script", "Accept", "*/*"}, false},
		{"websocket", []string{"Sec-Fetch-Mode", "websocket", "Sec-Fetch-Dest", "empty", "Connection", "Upgrade", "Upgrade", "websocket"}, false},

		// Through a service worker that passes each request on. A frame's
		// request looks the same as a page's there, so it is kept too.
		{"page, Chrome worker", []string{"Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "empty", "Accept", html}, true},
		{"page, Firefox worker", []string{"Sec-Fetch-Mode", "same-origin", "Sec-Fetch-Dest", "empty", "Accept", html}, true},
		{"same-origin fetch", []string{"Sec-Fetch-Mode", "same-origin", "Sec-Fetch-Dest", "empty", "Accept", "*/*"}, false},
		{"same-origin frame", []string{"Sec-Fetch-Mode", "same-origin", "Sec-Fetch-Dest", "iframe", "Accept", html}, false},
		{"fetch for HTML", []string{"Sec-Fetch-Mode", "cors", "Sec-Fetch-Dest", "empty", "Accept", "text/html"}, false},

		// The page client: a fetch for the browser, a visit for the person.
		{"page client visit", []string{"Sec-Fetch-Mode", "cors", "Sec-Fetch-Dest", "empty", "Accept", inertia, "X-Requested-With", "XMLHttpRequest", "X-Inertia", "true"}, true},
		{"page client partial reload", []string{"Sec-Fetch-Mode", "cors", "Sec-Fetch-Dest", "empty", "Accept", inertia, "X-Inertia", "true", "X-Inertia-Partial-Component", "Orders", "X-Inertia-Partial-Data", "orders"}, true},
		{"page client prefetch", []string{"Sec-Fetch-Mode", "cors", "Sec-Fetch-Dest", "empty", "Accept", inertia, "X-Inertia", "true", "Purpose", "prefetch"}, false},

		// Clients that do not say it.
		{"plain page", []string{"Accept", html}, true},
		{"plain page client visit", []string{"Accept", inertia, "X-Inertia", "true"}, true},
		{"plain script, any type", []string{"Accept", "*/*"}, true},
		{"plain request, no Accept", nil, true},
		{"plain stream", []string{"Accept", "text/event-stream"}, false},
		{"plain JSON", []string{"Accept", "application/json, text/plain, */*"}, false},
		{"plain image", []string{"Accept", image}, false},
		{"plain websocket", []string{"Connection", "Upgrade", "Upgrade", "websocket"}, false},
		{"plain websocket in a list", []string{"Connection", "Upgrade", "Upgrade", "h2c, WebSocket", "Accept", html}, false},
		{"plain page offering h2c", []string{"Connection", "Upgrade, HTTP2-Settings", "Upgrade", "h2c", "Accept", html}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// An address kept a moment before comes along.
			req := httptest.NewRequest("GET", "/orders?page=2", nil)
			for i := 0; i < len(c.headers); i += 2 {
				req.Header.Set(c.headers[i], c.headers[i+1])
			}

			before := newIntended(base64.RawURLEncoding.EncodeToString([]byte("/before")), intendedAge)
			w, err := chain(m, guard, req, before)

			// The answer is the same for every request.
			if err != nil || w.Code != 303 || w.Header().Get("Location") != "/login" || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("answer: %d %v %v", w.Code, err, w.Header())
			}

			got := cookieOf(w, intendedCookie)
			if !c.keep {
				if got != nil {
					t.Fatalf("set %v, want the cookie left alone", got)
				}

				return
			}

			if got == nil {
				t.Fatal("kept nothing")
			}

			next := httptest.NewRequest("POST", "/login", nil)
			next.AddCookie(got)
			if u := Intended(next, "/home"); u != "/orders?page=2" {
				t.Fatalf("Intended = %q", u)
			}
		})
	}
}

func TestIntended(t *testing.T) {
	// read returns what Intended gives for an intended cookie holding u,
	// encoded unless raw.
	read := func(u string, raw bool) string {
		if !raw {
			u = base64.RawURLEncoding.EncodeToString([]byte(u))
		}

		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(&http.Cookie{Name: intendedCookie, Value: u})

		return Intended(req, "/home")
	}

	// A safe URL comes back.
	if got := read("/orders/7", false); got != "/orders/7" {
		t.Fatalf("safe: %q", got)
	}

	// An unsafe one, however it got there, never leaves.
	long := "/" + strings.Repeat("a", maxIntended)
	for _, u := range []string{"//evil.test", "https://evil.test", "/\\evil.test", "", long, "/a b"} {
		if got := read(u, false); got != "/home" {
			t.Fatalf("%q: %q", u, got)
		}
	}

	// A value that is not base64 is the fallback.
	if got := read("/orders/7", true); got != "/home" {
		t.Fatalf("raw: %q", got)
	}

	// Nothing kept is the fallback.
	if got := Intended(httptest.NewRequest("GET", "/", nil), "/home"); got != "/home" {
		t.Fatalf("none: %q", got)
	}
}

func TestSamePath(t *testing.T) {
	safe := []string{
		"/", "/a", "/a/b?c=d", "/a?next=//b", "/a%20b", "/%E2%82%AC", "/tags/%23go",
		"/..//evil.test",                                                     // a path on this host after dot removal
		"/%252F%252Fevil.test",                                               // decodes once to /%2F%2F..., still a path
		"/dash?q=100%", "/a?b=%zz", "/a?next=%5C%5Cevil.test", "/a?x=%0D%0A", // the query is not decoded
	}
	for _, u := range safe {
		if !samePath(u) {
			t.Errorf("%q refused", u)
		}
	}

	unsafe := []string{
		"", "a", "evil.test", "https://evil.test", "javascript:alert(1)",
		"//evil.test", "///evil.test", "/\\evil.test", "\\\\evil.test", "/a\\b",
		"/%2F/evil.test", "/%2f%2fevil.test", "%2F%2Fevil.test", "/%5Cevil.test", "/%5cevil.test",
		"/\t/evil.test", "/%09/evil.test", "/\n", "/a%0d%0aSet-Cookie:x", "/\x00", "/%00", "/\x7f", "/%7F",
		"/%zz", "/%", "/%zz?q=1", "/%5C?q=1", "/a#b", "/?#%", // no raw fragment
		"/a?q=\\", "/a?q=\t", "/a?q=\r\n", "/a?q=\x00", // raw checks cover the query
		"/a b", "/caf\u00e9", "/a?q=b c", // printable ASCII only, as page's Redirect takes
	}
	for _, u := range unsafe {
		if samePath(u) {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestRequireLoginPanicsOnOtherSite(t *testing.T) {
	for _, p := range []string{"", "login", "//evil.test/login", "https://evil.test/login", "/\\evil.test"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("RequireLogin(%q) did not panic", p)
				}
			}()

			RequireLogin(p)
		}()
	}
}

func TestLoginLogoutSameRequest(t *testing.T) {
	m := newManager(t, "cookie")

	// After Login, User sees the user in the same request; after Logout,
	// nobody.
	var afterLogin, afterLogout bool
	_, err := chain(m, func(w http.ResponseWriter, r *http.Request) error {
		if err := Login(w, r, "u1"); err != nil {
			return err
		}

		_, afterLogin = User(r)

		if err := Logout(w, r); err != nil {
			return err
		}

		_, afterLogout = User(r)

		return nil
	}, httptest.NewRequest("POST", "/", nil), nil)
	if err != nil || !afterLogin || afterLogout {
		t.Fatalf("err %v, after login %v, after logout %v", err, afterLogin, afterLogout)
	}
}

func TestLoginWithoutAuthMiddleware(t *testing.T) {
	m := newManager(t, "cookie")

	// Login and Logout need the session, not auth.Middleware.
	h := func(w http.ResponseWriter, r *http.Request) error {
		if err := Login(w, r, "u1"); err != nil {
			return err
		}

		return Logout(w, r)
	}

	if err := m.Middleware(h)(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil)); err != nil {
		t.Fatal(err)
	}
}

func TestWithoutSessionMiddleware(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/", nil)

	// Login and Logout fail with ErrNoSession, never panic.
	if err := Login(w, r, "u1"); !errors.Is(err, ErrNoSession) {
		t.Fatalf("Login: %v", err)
	}

	if err := Logout(w, r); !errors.Is(err, ErrNoSession) {
		t.Fatalf("Logout: %v", err)
	}

	// A failed Logout still leaves no user for the rest of the request.
	withUser := r.WithContext(withState(r, "u1"))
	if err := Logout(w, withUser); !errors.Is(err, ErrNoSession) {
		t.Fatalf("Logout with a user: %v", err)
	}

	if id, ok := User(withUser); ok {
		t.Fatalf("User after failed Logout = %q", id)
	}

	// RequireLogin cannot keep the URL, so it fails too.
	if err := RequireLogin("/login")(whoami)(w, r); !errors.Is(err, ErrNoSession) {
		t.Fatalf("RequireLogin: %v", err)
	}

	// Intended falls back.
	if got := Intended(r, "/home"); got != "/home" {
		t.Fatalf("Intended = %q", got)
	}

	// The session driver is a wiring fault, not a guest: web answers 500.
	app := testkit.Router(t)
	app.Handle("GET /", whoami, Middleware(testSession{}))
	testkit.WantProblem(t, serve(app, r), 500, "internal")
}

func TestLoginRefusesEmptyUser(t *testing.T) {
	m := newManager(t, "cookie")

	_, err := chain(m, func(w http.ResponseWriter, r *http.Request) error {
		return Login(w, r, "")
	}, httptest.NewRequest("POST", "/", nil), nil)
	if err == nil || errors.Is(err, ErrNoSession) {
		t.Fatalf("err = %v", err)
	}
}

func TestSessionAndJWTSideBySide(t *testing.T) {
	m := newManager(t, "cookie")
	j := &testBearer{}
	tok := "good:api-user"

	// The browser group reads the session; the API group reads tokens.
	r := testkit.Router(t)
	r.Use(m.Middleware)
	r.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error { return Login(w, req, "web-user") })
	r.Group("/web", Middleware(testSession{}), Required).Handle("GET /me", whoami)
	r.Group("/api", Middleware(j), Required).Handle("GET /me", whoami)

	b := newBrowser(t, r)
	b.do("POST", "/login", "")

	// The session cookie works on the browser group only.
	if status, _, body := b.do("GET", "/web/me", ""); status != 200 || body != "web-user" {
		t.Fatalf("web with cookie: %d %q", status, body)
	}

	if status, _, _ := b.do("GET", "/api/me", ""); status != 401 {
		t.Fatalf("api with cookie: %d", status)
	}

	// The token works on the API group only.
	call := func(path string) int {
		req, _ := http.NewRequest("GET", b.srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)

		c := *b.srv.Client()
		status, _, _ := b.send(&c, req)

		return status
	}

	if status := call("/api/me"); status != 200 {
		t.Fatalf("api with token: %d", status)
	}

	if status := call("/web/me"); status != 401 {
		t.Fatalf("web with token: %d", status)
	}
}

// writeFirstApp returns browserApp plus routes that write before Login or Logout,
// and the place their results land.
func writeFirstApp(t *testing.T, m *session.Manager) (*web.Router, *writeFirstResult) {
	r := browserApp(t, m)
	res := &writeFirstResult{}

	r.Handle("POST /bye", func(w http.ResponseWriter, req *http.Request) error {
		io.WriteString(w, "Goodbye")
		res.err = Logout(w, req)
		res.user, _ = User(req)

		return nil
	})

	r.Handle("POST /hi", func(w http.ResponseWriter, req *http.Request) error {
		w.WriteHeader(http.StatusOK)
		res.err = Login(w, req, "u1")
		res.user, _ = User(req)

		return nil
	})

	return r, res
}

// writeFirstResult is what a late Login or Logout returned, and User after it.
type writeFirstResult struct {
	err  error
	user string
}

func TestLogoutAfterWrite(t *testing.T) {
	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			app, res := writeFirstApp(t, newManager(t, driver))
			b := newBrowser(t, app)
			b.do("POST", "/login", "user=u1")
			cookie := b.cookie()

			// Logout after the response started cannot clear the cookie, and
			// says so; User still reports no user for this request.
			if status, _, body := b.do("POST", "/bye", ""); status != 200 || body != "Goodbye" {
				t.Fatalf("bye: %d %q", status, body)
			}

			if !errors.Is(res.err, session.ErrSent) || res.user != "" {
				t.Fatalf("Logout = %v, User after = %q; want ErrSent and no user", res.err, res.user)
			}

			// The file driver still deleted the record, so the old cookie
			// is dead on the next request. The cookie driver keeps no
			// record, so the user stays logged in.
			want := map[string]int{"file": 401, "cookie": 200}[driver]
			if status := b.with(cookie, "/api/me"); status != want {
				t.Fatalf("after late Logout: %d, want %d", status, want)
			}

			if driver == "file" {
				if status, loc, _ := b.do("GET", "/dashboard", ""); status != 303 || loc != "/login" {
					t.Fatalf("dashboard after late Logout: %d %q", status, loc)
				}
			}
		})
	}
}

func TestLoginAfterWrite(t *testing.T) {
	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			app, res := writeFirstApp(t, newManager(t, driver))
			b := newBrowser(t, app)

			// Login after the response started changes nothing and says so;
			// User does not claim a login that never reaches the client.
			if status, _, _ := b.do("POST", "/hi", ""); status != 200 {
				t.Fatalf("hi: %d", status)
			}

			if !errors.Is(res.err, session.ErrSent) || res.user != "" {
				t.Fatalf("Login = %v, User after = %q; want ErrSent and no user", res.err, res.user)
			}

			if status, _, _ := b.do("GET", "/api/me", ""); status != 401 {
				t.Fatalf("after failed Login: %d", status)
			}
		})
	}
}

func TestSessionDriverChallenge(t *testing.T) {
	m := newManager(t, "cookie")
	r := testkit.Router(t)
	r.Use(m.Middleware)
	r.Handle("GET /me", whoami, Middleware(testSession{}), Required)

	// Every session-driver 401 names the Session scheme (RFC 9110, section
	// 15.5.2), whatever the request sent; no request data is reflected.
	for _, auth := range []string{"", "Bearer x.y.z", "Session evil", "Basic dTpw", "Session\r\nX: y"} {
		req := httptest.NewRequest("GET", "/me", nil)
		if auth != "" {
			req.Header["Authorization"] = []string{auth}
		}

		w := serve(r, req)
		testkit.WantProblem(t, w, 401, "unauthenticated")
		if h := w.Header().Values("WWW-Authenticate"); len(h) != 1 || h[0] != "Session" {
			t.Fatalf("%q: WWW-Authenticate = %q", auth, h)
		}
	}
}

// resolvesHome reports whether Location u, sent on a page of
// https://app.test, stays on app.test.
func resolvesHome(u string) bool {
	base, _ := url.Parse("https://app.test/login")
	ref, err := url.Parse(u)
	if err != nil {
		return false
	}

	got := base.ResolveReference(ref)

	return got.Scheme == "https" && got.Host == "app.test" && got.User == nil
}

// rawRequest parses one HTTP/1.1 request with the given request target and
// extra header lines, as a server would.
func rawRequest(t *testing.T, target, headers string) *http.Request {
	t.Helper()

	r, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET " + target + " HTTP/1.1\r\nHost: app.test\r\n" + headers + "\r\n")))
	if err != nil {
		t.Fatalf("%q: %v", target, err)
	}

	return r
}

func TestIntendedStaysOnSite(t *testing.T) {
	m := newManager(t, "cookie")
	guard := RequireLogin("/login")(whoami)

	// kept returns what Intended gives after a guest sends req.
	kept := func(t *testing.T, req *http.Request) string {
		t.Helper()

		w, err := chain(m, guard, req, nil)
		if err != nil || w.Code != 303 || w.Header().Get("Location") != "/login" {
			t.Fatalf("guard: %d %q %v", w.Code, w.Header().Get("Location"), err)
		}

		var got string
		chain(m, func(w http.ResponseWriter, r *http.Request) error {
			got = Intended(r, "/home")
			return nil
		}, httptest.NewRequest("GET", "/", nil), cookieOf(w, intendedCookie))

		return got
	}

	cases := []struct {
		name, target, headers, want string
	}{
		{"open redirect", "https://evil.test/x", "", "/x"},
		{"scheme-relative", "//evil.test/x", "", "/home"},
		{"triple slash", "///evil.test/x", "", "/home"},
		{"backslash", `/\evil.test`, "", "/home"},
		{"encoded backslash", "/%5Cevil.test", "", "/home"},
		{"encoded backslash lower", "/%5cevil.test", "", "/home"},
		{"encoded slash", "/%2F/evil.test", "", "/home"},
		{"encoded slashes", "/%2f%2fevil.test", "", "/home"},
		{"double-encoded", "/%252F%252Fevil.test", "", "/%252F%252Fevil.test"},
		{"double-encoded backslash", "/%255Cevil.test", "", "/%255Cevil.test"},
		{"fullwidth solidus raw", "/\uff0fevil.test", "", "/%EF%BC%8Fevil.test"},
		{"fullwidth solidus encoded", "/%EF%BC%8Fevil.test", "", "/%EF%BC%8Fevil.test"},
		{"division slash", "/%E2%88%95evil.test", "", "/%E2%88%95evil.test"},
		{"encoded tab", "/%09/evil.test", "", "/home"},
		{"encoded CR LF", "/x%0D%0ALocation:%20//evil.test", "", "/home"},
		{"encoded NUL", "/x%00", "", "/home"},
		{"Host elsewhere", "/orders", "X-Forwarded-Host: evil.test\r\n", "/orders"},
		{"query with //", "/a?next=//evil.test", "", "/a?next=//evil.test"},
		{"userinfo form", "/@evil.test", "", "/@evil.test"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := kept(t, rawRequest(t, c.target, c.headers))
			if got != c.want {
				t.Fatalf("Intended = %q, want %q", got, c.want)
			}

			if !resolvesHome(got) {
				t.Fatalf("%q leaves app.test", got)
			}
		})
	}

	// A Host header for another site changes nothing: only the path is kept.
	req := rawRequest(t, "/orders", "")
	req.Host = "evil.test"
	if got := kept(t, req); got != "/orders" {
		t.Fatalf("Host evil.test: %q", got)
	}

	// Raw tab, CR and LF cannot come in a request line, so set them on the
	// URL directly, as a buggy proxy or a test might.
	for _, p := range []string{"/a\tb", "/\t/evil.test", "/a\r\nb", "/\\evil.test"} {
		for _, u := range []*url.URL{{Path: p}, {Path: p, RawPath: p}} {
			req := httptest.NewRequest("GET", "/", nil)
			req.URL = u
			if got := kept(t, req); got != "/home" {
				t.Errorf("URL %#v: %q", u, got)
			}
		}
	}
}

// loginApp serves a login, a route that puts a value, a late login that
// writes first, and a route that shows the user and the value.
func loginApp(t *testing.T, driver string, afterWrite *error) *httptest.Server {
	t.Helper()

	m := newManager(t, driver)
	r := testkit.Router(t)
	r.Use(m.Middleware, Middleware(testSession{}))
	r.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error {
		return Login(w, req, req.FormValue("user"))
	})

	r.Handle("POST /write-first", func(w http.ResponseWriter, req *http.Request) error {
		io.WriteString(w, "hi")
		*afterWrite = Login(w, req, req.FormValue("user"))
		return nil
	})

	r.Handle("POST /mfa", func(w http.ResponseWriter, req *http.Request) error {
		session.From(req).Put("mfa_ok", "1")
		return nil
	})

	r.Handle("GET /state", func(w http.ResponseWriter, req *http.Request) error {
		u, _ := User(req)
		_, ok := session.From(req).Get("mfa_ok")
		io.WriteString(w, "user="+u+" present="+map[bool]string{true: "yes", false: "no"}[ok])
		return nil
	})

	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	return srv
}

// client sends form requests to srv and keeps the session cookie.
type client struct {
	t      *testing.T
	srv    *httptest.Server
	cookie string
}

// do sends method path with form and returns the body.
func (c *client) do(method, path string, form url.Values) string {
	req, err := http.NewRequest(method, c.srv.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		c.t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c.cookie != "" {
		req.Header.Set("Cookie", c.cookie)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}

	defer resp.Body.Close()

	// Keep the newest session cookie.
	for _, ck := range resp.Cookies() {
		if ck.Name == "__Host-session" {
			c.cookie = ck.Name + "=" + ck.Value
		}
	}

	b, _ := io.ReadAll(resp.Body)

	return string(b)
}

// TestLoginDropsPreviousUserData logs in as u1, puts a value, logs in as u2
// on the same session; the value must be gone.
func TestLoginDropsPreviousUserData(t *testing.T) {
	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			var afterWrite error
			c := &client{t: t, srv: loginApp(t, driver, &afterWrite)}

			// Log in as u1 and put a value.
			c.do("POST", "/login", url.Values{"user": {"u1"}})
			c.do("POST", "/mfa", nil)
			if got := c.do("GET", "/state", nil); got != "user=u1 present=yes" {
				t.Fatalf("after u1 login: %s", got)
			}

			// Log in as u2: u1's value is gone.
			c.do("POST", "/login", url.Values{"user": {"u2"}})
			if got := c.do("GET", "/state", nil); got != "user=u2 present=no" {
				t.Errorf("after u2 login: %s, want user=u2 present=no", got)
			}

			// The same user logging in again keeps the data.
			c.do("POST", "/mfa", nil)
			c.do("POST", "/login", url.Values{"user": {"u2"}})
			if got := c.do("GET", "/state", nil); got != "user=u2 present=yes" {
				t.Errorf("after u2 login again: %s, want user=u2 present=yes", got)
			}
		})
	}
}

// TestLoginOtherUserAfterWrite checks that a login as another user after the
// first write fails with ErrSent.
func TestLoginOtherUserAfterWrite(t *testing.T) {
	var afterWrite error
	c := &client{t: t, srv: loginApp(t, "cookie", &afterWrite)}

	// Log in as u1, then as u2 after the response started.
	c.do("POST", "/login", url.Values{"user": {"u1"}})
	c.do("POST", "/write-first", url.Values{"user": {"u2"}})
	if !errors.Is(afterWrite, session.ErrSent) {
		t.Fatalf("late Login = %v, want ErrSent", afterWrite)
	}

	// u1 is still the user.
	if got := c.do("GET", "/state", nil); got != "user=u1 present=no" {
		t.Errorf("after late login: %s, want user=u1 present=no", got)
	}
}
