package jwt

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/auth"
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

// rawAPI is the API the raw requests go to.
func rawAPI(t *testing.T, j *Driver) http.Handler {
	r := testkit.Router(t)
	r.Group("/api", auth.Middleware(j), auth.Required).Handle("GET /me", whoami)

	return r
}

func TestRawTokenRequestsRefused(t *testing.T) {
	j := newTestJWT(t)
	tok, _ := j.Issue("u1")
	_, p, s := splitToken(tok)
	w := newWire(t, rawAPI(t, j))

	// get sends a GET of /api/me with the raw header lines.
	get := func(headers string) *http.Response {
		return w.send("GET /api/me HTTP/1.1\r\nHost: app.test\r\nConnection: close\r\n" + headers + "\r\n")
	}

	// The good token over the wire. An obs-fold line is joined by the
	// server with a space (RFC 9112, section 5.2), which leaves the same
	// valid header, so it passes too.
	for _, h := range []string{"Authorization: Bearer " + tok + "\r\n", "Authorization: Bearer\r\n " + tok + "\r\n"} {
		if resp := get(h); resp.StatusCode != 200 {
			t.Fatalf("good token %q: %d", h[:24], resp.StatusCode)
		}
	}

	cases := map[string]string{
		"alg none unsigned":   "Authorization: Bearer " + enc(`{"alg":"none"}`) + "." + p + ".\r\n",
		"alg none copied sig": "Authorization: Bearer " + enc(`{"alg":"none"}`) + "." + p + "." + s + "\r\n",
		"HS256 header":        "Authorization: Bearer " + enc(`{"alg":"HS256"}`) + "." + p + "." + s + "\r\n",
		"two headers":         "Authorization: Bearer " + tok + "\r\nAuthorization: Bearer " + tok + "\r\n",
		"comma joined":        "Authorization: Bearer " + tok + ", Bearer " + tok + "\r\n",
		"no token":            "Authorization: Bearer\r\n",
		"tab separator":       "Authorization: Bearer\t" + tok + "\r\n",
		"trailing tab kept":   "Authorization: Bearer " + tok + "x\t\r\n",
		"basic":               "Authorization: Basic dTE6cA==\r\n",
		"oversized token":     "Authorization: Bearer " + strings.Repeat("A", maxToken+1) + "\r\n",
		"cookie only":         "Cookie: __Host-session=" + tok + "\r\n",
	}
	for name, h := range cases {
		resp := get(h)
		if resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") == "" {
			t.Errorf("%s: %d %q", name, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}

	// Bytes the HTTP server itself refuses: never a 200 or a 500.
	for name, h := range map[string]string{
		"NUL":            "Authorization: Bearer " + tok + "\x00\r\n",
		"bare CR":        "Authorization: Bearer " + tok[:20] + "\r" + tok[20:] + "\r\n",
		"space in name":  "Authorization : Bearer " + tok + "\r\n",
		"header too big": "Authorization: Bearer " + strings.Repeat("A", 2<<20) + "\r\n",
	} {
		resp := get(h)
		if resp.StatusCode == 200 || resp.StatusCode >= 500 {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
}
