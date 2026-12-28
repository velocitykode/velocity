package auth_test

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	stdlog "log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/jwt"
	authsession "go.vel.build/velocity/auth/session"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/session"
	_ "go.vel.build/velocity/session/cookie"
	_ "go.vel.build/velocity/session/file"
	"go.vel.build/velocity/web"
)

// jwtSeed is the JWT seed of the full-app tests.
var jwtSeed = bytes.Repeat([]byte{7}, 32)

// logSink is a log sink safe for concurrent writes.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p.
func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.Write(p)
}

// String returns everything logged.
func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.String()
}

// appRouter returns a router that logs to sink.
func appRouter(t *testing.T, sink io.Writer) *web.Router {
	t.Helper()

	logger, err := log.NewWriter(log.DefaultConfig(), sink)
	if err != nil {
		t.Fatal(err)
	}

	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	return r
}

// appKeys returns a fresh keyring.
func appKeys(t *testing.T) *crypt.Keyring {
	t.Helper()

	keys, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	if err != nil {
		t.Fatal(err)
	}

	return keys
}

// sessionConfig returns session settings for driver, with files under dir.
func sessionConfig(driver, dir string) session.Config {
	return session.Config{Driver: driver, Dir: dir, Idle: 30 * time.Minute, Absolute: 8 * time.Hour}
}

// appManager returns a session manager for driver, with files under dir.
func appManager(t *testing.T, driver, dir string) *session.Manager {
	t.Helper()

	m, err := session.New(sessionConfig(driver, dir), appKeys(t))
	if err != nil {
		t.Fatal(err)
	}

	return m
}

// appJWT returns the JWT driver of the full-app tests.
func appJWT(t *testing.T) *jwt.Driver {
	t.Helper()

	j, err := jwt.New(jwt.Config{
		Key:      config.NewSecret(base64.StdEncoding.EncodeToString(jwtSeed)),
		Issuer:   "https://shop.test",
		Audience: "shop-api",
		TTL:      15 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	return j
}

// whoHandler answers the request's user, or "-".
func whoHandler(w http.ResponseWriter, r *http.Request) error {
	id, ok := auth.User(r)
	if !ok {
		id = "-"
	}

	_, err := io.WriteString(w, id)

	return err
}

// loginHandler logs in u1, then sends the browser to Intended.
func loginHandler(w http.ResponseWriter, r *http.Request) error {
	if err := auth.Login(w, r, "u1"); err != nil {
		return err
	}

	w.Header().Set("Location", auth.Intended(r, "/home"))
	w.WriteHeader(http.StatusSeeOther)

	return nil
}

// logoutHandler logs out and sends the browser home.
func logoutHandler(w http.ResponseWriter, r *http.Request) error {
	if err := auth.Logout(w, r); err != nil {
		return err
	}

	w.Header().Set("Location", "/")
	w.WriteHeader(http.StatusSeeOther)

	return nil
}

// newApp is the app the full-app tests send requests to: a browser group on the session
// driver and an API group on the JWT driver, under one session middleware.
func newApp(t *testing.T, m *session.Manager, j *jwt.Driver, sink io.Writer) *web.Router {
	t.Helper()

	r := appRouter(t, sink)
	r.Use(m.Middleware)

	browser := r.Group("", auth.Middleware(authsession.Driver))
	browser.Handle("POST /login", loginHandler)
	browser.Handle("POST /logout", logoutHandler)
	browser.Handle("GET /dash", whoHandler, auth.RequireLogin("/login"))
	browser.Handle("GET /files/{p...}", whoHandler, auth.RequireLogin("/login"))
	browser.Handle("POST /dash", whoHandler, auth.RequireLogin("/login"))
	browser.Handle("GET /open", whoHandler)
	browser.Handle("POST /put", putHandler)

	api := r.Group("/api", auth.Middleware(j), auth.Required)
	api.Handle("GET /me", whoHandler)
	api.Handle("POST /me", whoHandler)

	return r
}

// appServer is a TLS test server on 127.0.0.1 with a client that does not
// follow redirects.
type appServer struct {
	t      *testing.T
	srv    *httptest.Server
	client *http.Client
}

// startServer starts h over TLS; the test's cleanup stops it.
func startServer(t *testing.T, h http.Handler) *appServer {
	t.Helper()

	// Start it with its connection log silenced: closing it drops the
	// client's idle connections mid-handshake.
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ErrorLog = stdlog.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)

	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return &appServer{t: t, srv: srv, client: client}
}

// appResponse is a response with its body read.
type appResponse struct {
	*http.Response
	body string
}

// do sends method path with the header pairs and returns the response.
func (s *appServer) do(method, path string, headers ...string) appResponse {
	s.t.Helper()

	req, err := http.NewRequest(method, s.srv.URL+path, nil)
	if err != nil {
		s.t.Fatal(err)
	}

	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}

	resp, err := s.client.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}

	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatal(err)
	}

	return appResponse{resp, string(b)}
}

// raw writes the request line with target on a new TLS connection and
// returns the response, so the target reaches the server unchanged.
func (s *appServer) raw(method, target string, headers ...string) appResponse {
	s.t.Helper()

	// Dial with the server's certificate.
	pool := x509.NewCertPool()
	pool.AddCert(s.srv.Certificate())
	conn, err := tls.Dial("tcp", s.srv.Listener.Addr().String(), &tls.Config{RootCAs: pool, ServerName: "example.com"})
	if err != nil {
		s.t.Fatal(err)
	}

	defer conn.Close()

	conn.SetDeadline(time.Now().Add(5 * time.Second))

	// Write the request as given.
	var b strings.Builder
	b.WriteString(method + " " + target + " HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n")
	for i := 0; i+1 < len(headers); i += 2 {
		b.WriteString(headers[i] + ": " + headers[i+1] + "\r\n")
	}

	b.WriteString("\r\n")
	if _, err := io.WriteString(conn, b.String()); err != nil {
		s.t.Fatal(err)
	}

	// Read one response.
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
	if err != nil {
		s.t.Fatalf("%q: %v", target, err)
	}

	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	return appResponse{resp, string(body)}
}

// sessionCookie returns the session cookie's Set-Cookie line, or "".
func (r appResponse) sessionCookie() string {
	for _, v := range r.Header.Values("Set-Cookie") {
		if strings.HasPrefix(v, "__Host-session=") {
			return v
		}
	}

	return ""
}

// cookie returns the Cookie header value for the session cookie r set. It
// fails when r set none or only deleted it.
func (r appResponse) cookie(t *testing.T) string {
	t.Helper()

	line := r.sessionCookie()
	pair, _, _ := strings.Cut(line, ";")
	if line == "" || pair == "__Host-session=" {
		t.Fatalf("no session cookie set; status %d, Set-Cookie %q", r.StatusCode, r.Header.Values("Set-Cookie"))
	}

	return pair
}

// intendedPair returns the Cookie header value for the intended cookie r
// set, or "".
func (r appResponse) intendedPair() string {
	for _, v := range r.Header.Values("Set-Cookie") {
		if pair, _, _ := strings.Cut(v, ";"); strings.HasPrefix(pair, "__Host-intended=") && pair != "__Host-intended=" {
			return pair
		}
	}

	return ""
}

// intended returns intendedPair, failing when r set no intended cookie.
func (r appResponse) intended(t *testing.T) string {
	t.Helper()

	pair := r.intendedPair()
	if pair == "" {
		t.Fatalf("no intended cookie set; status %d, Set-Cookie %q", r.StatusCode, r.Header.Values("Set-Cookie"))
	}

	return pair
}

// guest makes a pre-login session, visits the protected path with it, and
// returns the Cookie header with the session and the intended cookie.
func (s *appServer) guest(t *testing.T, path string) string {
	t.Helper()

	p := s.do("POST", "/put").cookie(t)
	r := s.do("GET", path, "Cookie", p)
	r.want(t, "guest "+path, http.StatusSeeOther, "")

	return p + "; " + r.intended(t)
}

// want fails unless r has status and, when body is not "", that body.
func (r appResponse) want(t *testing.T, what string, status int, body string) {
	t.Helper()

	if r.StatusCode != status || (body != "" && r.body != body) {
		t.Fatalf("%s: got %d %q, want %d %q", what, r.StatusCode, r.body, status, body)
	}
}

// fileHeader is the size of a file store record's header (expiry and
// version); the record data follows it.
const fileHeader = 16

// markerGuest starts the data of a "moved" marker Renew leaves at the old ID,
// and markerSigned one left for a signed-in session; the new ID follows it,
// as 64 hex characters.
const (
	markerGuest  = 0x80
	markerSigned = 0x81
)

// isMarkerFile reports whether b, a record file, holds a marker.
func isMarkerFile(b []byte) bool {
	return len(b) == fileHeader+1+64 && (b[fileHeader] == markerGuest || b[fileHeader] == markerSigned)
}

// scan reads the record files in dir and returns the IDs of the session
// records, and each marker's ID mapped to the ID it points at.
func scan(t *testing.T, dir string) (live []string, moved map[string]string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	moved = map[string]string{}
	for _, e := range entries {
		if len(e.Name()) != 64 {
			continue
		}

		// Tell a marker from session data by its first data byte.
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}

		if isMarkerFile(b) {
			moved[e.Name()] = string(b[fileHeader+1:])
			continue
		}

		live = append(live, e.Name())
	}

	return live, moved
}

// records counts the session records in dir, markers left out.
func records(t *testing.T, dir string) int {
	t.Helper()

	live, _ := scan(t, dir)

	return len(live)
}

// wantMovedTo fails unless dir holds exactly one session record and one
// marker, at another ID, that points at it, and returns the record's ID.
func wantMovedTo(t *testing.T, dir string) string {
	t.Helper()

	live, moved := scan(t, dir)
	if len(live) != 1 || len(moved) != 1 {
		t.Fatalf("records %v, markers %v; want one of each", live, moved)
	}

	for from, to := range moved {
		if to != live[0] || from == to {
			t.Fatalf("marker %s points at %s, want the live record %s", from, to, live[0])
		}
	}

	return live[0]
}

// hasCookie reports whether the header pairs send a Cookie.
func hasCookie(headers []string) bool {
	for i := 0; i < len(headers); i += 2 {
		if headers[i] == "Cookie" {
			return true
		}
	}

	return false
}

// gate holds requests that carry its name in X-Gate after their session
// loaded, until the test releases them.
type gate struct {
	in  chan struct{}
	out chan struct{}
}

// gates are the gates of one app, by name.
type gates struct {
	mu sync.Mutex
	m  map[string]*gate
}

// get returns the gate called name, making it on first use.
func (g *gates) get(name string) *gate {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.m == nil {
		g.m = make(map[string]*gate)
	}

	gt, ok := g.m[name]
	if !ok {
		gt = &gate{in: make(chan struct{}), out: make(chan struct{})}
		g.m[name] = gt
	}

	return gt
}

// mw holds a request with an X-Gate header until its gate opens.
func (g *gates) mw(next web.Handler) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		if name := r.Header.Get("X-Gate"); name != "" {
			gt := g.get(name)
			gt.in <- struct{}{}
			<-gt.out
		}

		return next(w, r)
	}
}

// arrived waits until n requests reached gate name.
func (g *gates) arrived(t *testing.T, name string, n int) {
	t.Helper()

	gt := g.get(name)
	for i := range n {
		select {
		case <-gt.in:
		case <-time.After(10 * time.Second):
			t.Fatalf("gate %s: %d of %d requests arrived", name, i, n)
		}
	}
}

// open releases every request held at gate name.
func (g *gates) open(name string) { close(g.get(name).out) }

// putHandler puts a value and answers ok.
func putHandler(w http.ResponseWriter, r *http.Request) error {
	session.From(r).Put("k", "v")
	_, err := io.WriteString(w, "ok")

	return err
}

// flashHandler flashes a message and answers ok.
func flashHandler(w http.ResponseWriter, r *http.Request) error {
	session.From(r).Flash("status", "saved")
	_, err := io.WriteString(w, "ok")

	return err
}

// renewHandler renews the session and answers ok.
func renewHandler(w http.ResponseWriter, r *http.Request) error {
	if err := session.From(r).Renew(); err != nil {
		return err
	}

	_, err := io.WriteString(w, "ok")

	return err
}

// reloginHandler logs out, then logs in u2, in one request.
func reloginHandler(w http.ResponseWriter, r *http.Request) error {
	if err := auth.Logout(w, r); err != nil {
		return err
	}

	if err := auth.Login(w, r, "u2"); err != nil {
		return err
	}

	w.Header().Set("Location", "/home")
	w.WriteHeader(http.StatusSeeOther)

	return nil
}

// gatedApp is the app of these tests: the browser routes behind a gate, after
// the session and auth middleware, and a JWT API group.
func gatedApp(t *testing.T, m *session.Manager, j *jwt.Driver, sink io.Writer, g *gates) *web.Router {
	t.Helper()

	r := appRouter(t, sink)
	r.Use(m.Middleware)

	b := r.Group("", auth.Middleware(authsession.Driver), g.mw)
	b.Handle("POST /login", loginHandler)
	b.Handle("POST /logout", logoutHandler)
	b.Handle("POST /relogin", reloginHandler)
	b.Handle("GET /who", whoHandler)
	b.Handle("POST /put", putHandler)
	b.Handle("POST /flash", flashHandler)
	b.Handle("POST /renew", renewHandler)
	b.Handle("GET /dash", whoHandler, auth.RequireLogin("/login"))
	b.Handle("GET /files/{p...}", whoHandler, auth.RequireLogin("/login"))
	b.Handle("GET /req", whoHandler, auth.Required)
	b.Handle("GET /mixed", whoHandler, auth.Middleware(j), auth.Required)

	api := r.Group("/api", auth.Middleware(j), auth.Required)
	api.Handle("GET /me", whoHandler)

	return r
}

// gatedSetup returns a file-driver app with its folder, log and gates.
func gatedSetup(t *testing.T) (*appServer, string, *logSink, *gates) {
	t.Helper()

	dir := t.TempDir()
	sink := &logSink{}
	g := &gates{}
	s := startServer(t, gatedApp(t, appManager(t, "file", dir), appJWT(t), sink, g))

	return s, dir, sink, g
}

// try sends method path with the header pairs from any goroutine.
func (s *appServer) try(method, path string, headers ...string) (appResponse, error) {
	req, err := http.NewRequest(method, s.srv.URL+path, nil)
	if err != nil {
		return appResponse{}, err
	}

	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return appResponse{}, err
	}

	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)

	return appResponse{resp, string(b)}, err
}

// call is one request a test sends in the background.
type call struct {
	method, path string
	headers      []string
}

// spawn sends each call in its own goroutine; wait returns the responses
// in order.
func (s *appServer) spawn(calls ...call) (wait func() []appResponse) {
	out := make([]appResponse, len(calls))
	errs := make([]error, len(calls))
	var wg sync.WaitGroup
	for i, c := range calls {
		wg.Go(func() { out[i], errs[i] = s.try(c.method, c.path, c.headers...) })
	}

	return func() []appResponse {
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			s.t.Fatal(err)
		}

		return out
	}
}

// recordPath returns the path of the one session record in dir, markers
// left out.
func recordPath(t *testing.T, dir string) string {
	t.Helper()

	live, _ := scan(t, dir)
	if len(live) != 1 {
		t.Fatalf("want one record in %s, found %d", dir, len(live))
	}

	return filepath.Join(dir, live[0])
}

// editRecord rewrites the one record in dir with edit.
func editRecord(t *testing.T, dir string, edit func([]byte) []byte) {
	t.Helper()

	p := recordPath(t, dir)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(p, edit(b), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ageSeen moves the idle clock in the one record in dir back by d, so the
// next read pushes it: the record header is 16 bytes, then the format
// byte, created and seen.
func ageSeen(t *testing.T, dir string, d time.Duration) {
	t.Helper()

	editRecord(t, dir, func(b []byte) []byte {
		seen := int64(binary.BigEndian.Uint64(b[25:33]))
		binary.BigEndian.PutUint64(b[25:33], uint64(seen-int64(d/time.Second)))

		return b
	})
}

// hexID matches a session ID in text.
var hexID = regexp.MustCompile(`[0-9a-f]{64}`)

// clean fails if the log holds a session ID or one of the cookie values.
func clean(t *testing.T, log string, cookies ...string) {
	t.Helper()

	if id := hexID.FindString(log); id != "" {
		t.Fatalf("log holds a session ID %s:\n%s", id, log)
	}

	for _, c := range cookies {
		_, v, _ := strings.Cut(c, "=")
		if v != "" && strings.Contains(log, v) {
			t.Fatalf("log holds the cookie value %q", v)
		}
	}
}

// refused fails unless r is web's 500 with no Set-Cookie and no Location
// from the handler.
func refused(t *testing.T, what string, r appResponse) {
	t.Helper()

	switch {
	case r.StatusCode != http.StatusInternalServerError:
		t.Fatalf("%s: status %d %q, want 500", what, r.StatusCode, r.body)
	case len(r.Header.Values("Set-Cookie")) != 0:
		t.Fatalf("%s: 500 sets %q", what, r.Header.Values("Set-Cookie"))
	case r.Header.Get("Location") != "":
		t.Fatalf("%s: 500 leaks Location %q", what, r.Header.Get("Location"))
	case hexID.MatchString(r.body):
		t.Fatalf("%s: body holds an ID: %s", what, r.body)
	}
}

// diskApp is a file-driver app on keys the test holds, so it can mint a cookie
// for any ID, with the routes and gates of gatedApp.
type diskApp struct {
	*appServer
	dir  string
	keys *crypt.Keyring
	sink *logSink
	g    *gates
}

// diskSetup starts a diskApp with session settings cfg; Dir is replaced by a
// fresh folder.
func diskSetup(t *testing.T, cfg session.Config) *diskApp {
	t.Helper()

	// Make the manager on known keys.
	cfg.Driver, cfg.Dir = "file", t.TempDir()
	keys := appKeys(t)
	m, err := session.New(cfg, keys)
	if err != nil {
		t.Fatal(err)
	}

	// Serve the gated app.
	sink, g := &logSink{}, &gates{}
	s := startServer(t, gatedApp(t, m, appJWT(t), sink, g))

	return &diskApp{appServer: s, dir: cfg.Dir, keys: keys, sink: sink, g: g}
}

// cookieFor returns the Cookie header value that names the store ID id.
func (a *diskApp) cookieFor(t *testing.T, id string) string {
	t.Helper()

	// Encrypt the ID under the file driver's purpose.
	v, err := a.keys.Encrypt("cookie:session-id", []byte(id))
	if err != nil {
		t.Fatal(err)
	}

	return "__Host-session=" + v
}

// put writes a record file for id: the expiry, the version, then data.
func (a *diskApp) put(t *testing.T, id string, exp time.Time, version uint64, data []byte) {
	t.Helper()

	// Write the header, then the data.
	b := binary.BigEndian.AppendUint64(nil, uint64(exp.Unix()))
	b = binary.BigEndian.AppendUint64(b, version)
	if err := os.WriteFile(filepath.Join(a.dir, id), append(b, data...), 0o600); err != nil {
		t.Fatal(err)
	}
}

// exists reports whether dir holds a file called name.
func (a *diskApp) exists(t *testing.T, name string) bool {
	t.Helper()

	_, err := os.Stat(filepath.Join(a.dir, name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	return err == nil
}

// files returns the names in dir.
func (a *diskApp) files(t *testing.T) []string {
	t.Helper()

	entries, err := os.ReadDir(a.dir)
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}

	return names
}

// fakeID returns a valid store ID made of the hex digit c.
func fakeID(c byte) string { return strings.Repeat(string(c), 64) }

// markerTo returns the data of a marker that points at target.
func markerTo(target string) []byte { return append([]byte{markerGuest}, target...) }

// idOf returns the store ID of the one session record in the folder.
func (a *diskApp) idOf(t *testing.T) string {
	t.Helper()

	return filepath.Base(recordPath(t, a.dir))
}

// later is an expiry an hour away.
func later() time.Time { return time.Now().Add(time.Hour) }
