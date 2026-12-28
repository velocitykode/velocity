package auth

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/internal/testkit"
)

// wire is a server on 127.0.0.1 that takes raw request bytes.
type wire struct {
	t   *testing.T
	srv *httptest.Server
}

// newWire starts h on 127.0.0.1; the test's cleanup stops it.
func newWire(t *testing.T, h http.Handler) *wire {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	return &wire{t: t, srv: srv}
}

// send writes raw on a new connection and reads one response.
func (w *wire) send(raw string) *http.Response {
	w.t.Helper()

	conn, err := net.Dial("tcp", w.srv.Listener.Addr().String())
	if err != nil {
		w.t.Fatal(err)
	}
	defer conn.Close()

	// The server may answer and close before it reads everything, as for
	// a header over its limit, so a write error is not fatal.
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(conn, raw)

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		w.t.Fatalf("%.80q: %v", raw, err)
	}

	resp.Body.Close()

	return resp
}

// rawApp is the browser app the raw requests go to. /login answers
// with Intended as the raw Location, so the test sees exactly what auth gave.
func rawApp(t *testing.T) http.Handler {
	r := testkit.Router(t)
	r.Use(newManager(t, "cookie").Middleware)

	browser := r.Group("", Middleware(testSession{}))
	browser.Handle("POST /login", func(w http.ResponseWriter, req *http.Request) error {
		if err := Login(w, req, "u1"); err != nil {
			return err
		}

		w.Header().Set("Location", Intended(req, "/home"))
		w.WriteHeader(http.StatusSeeOther)

		return nil
	})
	browser.Handle("GET /", whoami, RequireLogin("/login"))

	return r
}

func TestRawRedirectsStayOnSite(t *testing.T) {
	w := newWire(t, rawApp(t))

	// visit sends a guest GET with the raw request target and Host. It
	// reports whether the answer was a 303 to /login, and returns the
	// intended cookie, or "" when nothing was kept.
	visit := func(target, host string) (bool, string) {
		resp := w.send("GET " + target + " HTTP/1.1\r\nHost: " + host + "\r\nConnection: close\r\n\r\n")
		if resp.StatusCode != 303 || resp.Header.Get("Location") != "/login" {
			return false, ""
		}

		for _, c := range resp.Cookies() {
			if c.Name == intendedCookie {
				return true, c.Name + "=" + c.Value
			}
		}

		return true, ""
	}

	// login posts to /login with cookie and returns the Location.
	login := func(cookie string) string {
		resp := w.send("POST /login HTTP/1.1\r\nHost: app.test\r\nConnection: close\r\nCookie: " + cookie + "\r\nContent-Length: 0\r\n\r\n")

		return resp.Header.Get("Location")
	}

	cases := []struct {
		name, target, host, want string
	}{
		{"plain", "/orders?id=7", "app.test", "/orders?id=7"},
		{"bare percent in query", "/orders?q=100%", "app.test", "/orders?q=100%"},
		{"absolute form", "http://evil.test/orders", "evil.test", "/orders"},
		{"Host elsewhere", "/orders", "evil.test", "/orders"},
		{"encoded backslash", "/%5Cevil.test", "app.test", "/home"},
		{"encoded slashes", "/%2F%2Fevil.test", "app.test", "/home"},
		{"encoded slash after", "/%2F/evil.test", "app.test", "/home"},
		{"double-encoded", "/%252F%252Fevil.test", "app.test", "/%252F%252Fevil.test"},
		{"fullwidth solidus", "/%EF%BC%8Fevil.test", "app.test", "/%EF%BC%8Fevil.test"},
		{"division slash", "/%E2%88%95evil.test", "app.test", "/%E2%88%95evil.test"},
		{"encoded CRLF", "/x%0D%0ASet-Cookie:%20a=b", "app.test", "/home"},
		{"encoded tab", "/%09/evil.test", "app.test", "/home"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ok, cookie := visit(c.target, c.host)
			if !ok {
				t.Fatal("no 303 to /login")
			}

			// A URL that is not kept leaves no cookie at all.
			if (cookie == "") != (c.want == "/home") {
				t.Fatalf("cookie %q for want %q", cookie, c.want)
			}

			got := login(cookie)
			if got != c.want || !resolvesHome(got) {
				t.Fatalf("Location %q, want %q", got, c.want)
			}
		})
	}

	// Raw "\" and "//" in the request line: the router cleans or refuses
	// the path before RequireLogin runs; whatever happens, a later login
	// never lands off the site.
	for _, target := range []string{"//evil.test/x", `/\evil.test`, "///evil.test"} {
		resp := w.send("GET " + target + " HTTP/1.1\r\nHost: app.test\r\nConnection: close\r\n\r\n")
		for _, c := range resp.Cookies() {
			if got := login(c.Name + "=" + c.Value); !resolvesHome(got) || strings.HasPrefix(got, "//") {
				t.Errorf("%q: login went to %q", target, got)
			}
		}

		t.Logf("%q: %d Location %q, %d cookies", target, resp.StatusCode, resp.Header.Get("Location"), len(resp.Cookies()))
		if loc := resp.Header.Get("Location"); loc != "" && !resolvesHome(loc) {
			t.Errorf("%q: %d to %q", target, resp.StatusCode, loc)
		}
	}
}
