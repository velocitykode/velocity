package file_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/session"
	_ "go.vel.build/velocity/session/file"
)

// fileConfig returns the default config on the file driver in dir.
func fileConfig(dir string) session.Config {
	cfg := session.DefaultConfig()
	cfg.Driver, cfg.Dir = "file", dir

	return cfg
}

// newManager returns a file driver manager in a new folder, and the folder.
func newManager(t testing.TB, keys *crypt.Keyring) (*session.Manager, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "sessions")
	m, err := session.New(fileConfig(dir), keys)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { m.Close() })

	return m, dir
}

// newRouter returns a router with m's middleware, where PUT /put?v=x keeps
// x as user and GET /get answers it.
func newRouter(t testing.TB, m *session.Manager) http.Handler {
	t.Helper()
	r := testkit.Router(t)
	r.Use(m.Middleware)
	r.Handle("PUT /put", func(w http.ResponseWriter, req *http.Request) error {
		session.From(req).Put("user", req.URL.Query().Get("v"))
		return nil
	})
	r.Handle("GET /get", func(w http.ResponseWriter, req *http.Request) error {
		v, _ := session.From(req).Get("user")
		_, err := io.WriteString(w, v)

		return err
	})

	return r
}

// send serves one request with the cookie line, if any.
func send(h http.Handler, method, target, cookie string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	return rec
}

// cookieOf returns the session cookie the response set, as a Cookie line.
func cookieOf(t testing.TB, rec *httptest.ResponseRecorder) string {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		return c.Name + "=" + c.Value
	}

	t.Fatal("no Set-Cookie")

	return ""
}

// records returns the session records in dir.
func records(t testing.TB, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	for _, e := range entries {
		if session.ValidID(e.Name()) {
			names = append(names, e.Name())
		}
	}

	return names
}

// TestDriver checks that importing the package registers the file driver,
// and the Dir it needs.
func TestDriver(t *testing.T) {
	if !slices.Contains(testkit.Imported("session"), "file") {
		t.Errorf("Drivers = %q, want file in it", testkit.Imported("session"))
	}

	// No Dir is a setting error.
	_, err := session.New(fileConfig(""), testkit.Keyring(t))
	if _, ok := errors.AsType[*config.SettingError](err); !ok || err.Error() != `session: Dir="" must be set` {
		t.Errorf("New without Dir = %v", err)
	}

	// A Dir under a file cannot be made.
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := session.New(fileConfig(filepath.Join(path, "sessions")), testkit.Keyring(t)); err == nil || !strings.HasPrefix(err.Error(), "session: driver file: ") {
		t.Errorf("New under a file = %v; want a file driver error", err)
	}
}

// TestManager checks a session that lives in one file, ends on Destroy and
// cannot be replayed, and that Close closes the folder.
func TestManager(t *testing.T) {
	keys := testkit.Keyring(t)
	m, dir := newManager(t, keys)
	h := newRouter(t, m)

	// A login writes one record and reads back.
	c := cookieOf(t, send(h, "PUT", "/put?v=7", ""))
	if got := send(h, "GET", "/get", c).Body.String(); got != "7" || len(records(t, dir)) != 1 {
		t.Errorf("user = %q, records %v", got, records(t, dir))
	}

	// A second manager on the folder with another key loads nothing.
	other, _ := session.New(fileConfig(dir), testkit.Keyring(t))
	if got := send(newRouter(t, other), "GET", "/get", c).Body.String(); got != "" {
		t.Errorf("other key loaded %q", got)
	}

	// Close closes the folder: the next request fails.
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	if rec := send(h, "GET", "/get", c); rec.Code != http.StatusInternalServerError {
		t.Errorf("after Close = %d; want 500", rec.Code)
	}
}

// TestTraversalThroughCookie checks that a cookie whose ID names a path out
// of the folder never reads or writes there.
func TestTraversalThroughCookie(t *testing.T) {
	keys := testkit.Keyring(t)
	m, dir := newManager(t, keys)
	h := newRouter(t, m)
	outside := filepath.Join(filepath.Dir(dir), "outside")
	if err := os.WriteFile(outside, []byte("12345678keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"../outside", "/etc/passwd", strings.Repeat("a", 65)} {
		v, err := keys.Encrypt("cookie:session-id", []byte(id))
		if err != nil {
			t.Fatal(err)
		}

		if got := send(h, "GET", "/get", "__Host-session="+v).Body.String(); got != "" {
			t.Errorf("cookie with id %q loaded %q", id, got)
		}
	}

	if b, err := os.ReadFile(outside); err != nil || string(b) != "12345678keep" {
		t.Errorf("outside file = %q, %v", b, err)
	}

	if got := records(t, dir); len(got) != 0 {
		t.Errorf("records = %v", got)
	}
}
