package session

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/validate"
	"go.vel.build/velocity/web"
)

// testCfg is a config with the default timeouts and the test-cookie driver.
var testCfg = Config{Driver: "test-cookie", Idle: 30 * time.Minute, Absolute: 8 * time.Hour}

// cookieManager returns a cookie driver manager.
func cookieManager(t *testing.T) *Manager {
	t.Helper()
	m, err := New(testCfg, testkit.Keyring(t))
	if err != nil {
		t.Fatal(err)
	}

	return m
}

// fileManager returns a manager on fileDriver and its Dir.
func fileManager(t *testing.T) (*Manager, string) {
	t.Helper()
	cfg := testCfg
	cfg.Driver = "test-file"
	cfg.Dir = filepath.Join(t.TempDir(), "sessions")
	m, err := New(cfg, testkit.Keyring(t))
	if err != nil {
		t.Fatal(err)
	}

	return m, cfg.Dir
}

// newRouter returns a web router with m's middleware global and routes
// added by add.
func newRouter(t *testing.T, m *Manager, add func(r *web.Router)) *web.Router {
	t.Helper()
	r := testkit.Router(t)
	r.Use(m.Middleware)
	add(r)

	return r
}

// send serves one request with the cookie value, if any.
func send(h http.Handler, method, target, cookie string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	return rec
}

// setCookies returns the response's Set-Cookie lines.
func setCookies(rec *httptest.ResponseRecorder) []string {
	return rec.Result().Header.Values("Set-Cookie")
}

// cookieValue returns the value of the one session Set-Cookie, failing the
// test unless there is exactly one.
func cookieValue(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	lines := setCookies(rec)
	if len(lines) != 1 {
		t.Fatalf("Set-Cookie = %q; want one", lines)
	}

	v, ok := strings.CutPrefix(lines[0], cookieName+"=")
	if !ok {
		t.Fatalf("Set-Cookie = %q; want %s", lines[0], cookieName)
	}

	v, ok = strings.CutSuffix(v, cookieAttrs)
	if !ok {
		t.Fatalf("Set-Cookie = %q; want attributes %q", lines[0], cookieAttrs)
	}

	return v
}

// kv is a route that answers a session value as the body: GET /get?k=key,
// and sets one with PUT /put?k=key&v=value.
func kv(r *web.Router) {
	r.Handle("GET /get", func(w http.ResponseWriter, req *http.Request) error {
		v, ok := From(req).Get(req.URL.Query().Get("k"))
		if !ok {
			v = "<none>"
		}

		_, err := io.WriteString(w, v)

		return err
	})
	r.Handle("PUT /put", func(w http.ResponseWriter, req *http.Request) error {
		From(req).Put(req.URL.Query().Get("k"), req.URL.Query().Get("v"))
		return nil
	})
	r.Handle("POST /renew", func(w http.ResponseWriter, req *http.Request) error {
		return From(req).Renew()
	})
	r.Handle("POST /destroy", func(w http.ResponseWriter, req *http.Request) error {
		return From(req).Destroy()
	})
}

// get reads key through the kv routes.
func get(t *testing.T, h http.Handler, cookie, key string) string {
	t.Helper()
	rec := send(h, "GET", "/get?k="+key, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /get = %d %s", rec.Code, rec.Body)
	}

	return rec.Body.String()
}

func TestNewChecks(t *testing.T) {
	keys := testkit.Keyring(t)
	tests := []struct {
		name string
		cfg  Config
		keys *crypt.Keyring
	}{
		{"empty driver", Config{Idle: time.Minute, Absolute: time.Hour}, keys},
		{"database driver", Config{Driver: "database", Idle: time.Minute, Absolute: time.Hour}, keys},
		{"Cookie in capitals", Config{Driver: "Cookie", Idle: time.Minute, Absolute: time.Hour}, keys},
		{"nil keys", testCfg, nil},
		{"zero idle", Config{Driver: "test-cookie", Absolute: time.Hour}, keys},
		{"negative absolute", Config{Driver: "test-cookie", Idle: time.Minute, Absolute: -time.Hour}, keys},
		{"file with zero idle", Config{Driver: "test-file", Dir: t.TempDir(), Absolute: time.Hour}, keys},
		{"file with no dir", Config{Driver: "test-file", Idle: time.Minute, Absolute: time.Hour}, keys},
		{"failing driver", Config{Driver: "test-fail", Idle: time.Minute, Absolute: time.Hour}, keys},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if m, err := New(tt.cfg, tt.keys); err == nil || m != nil {
				t.Errorf("New = %v, %v; want an error", m, err)
			}
		})
	}
}

// TestNewMessages checks the text of each error New gives.
func TestNewMessages(t *testing.T) {
	keys := testkit.Keyring(t)
	for _, tt := range []struct {
		cfg  Config
		keys *crypt.Keyring
		want string
	}{
		{Config{}, keys, "session: Idle=0s must be above zero\nsession: Absolute=0s must be above zero"},
		{Config{Idle: -time.Minute, Absolute: time.Hour}, nil, "session: Idle=-1m0s must be above zero\nsession: Keyring is nil"},
		{Config{Idle: time.Minute, Absolute: -time.Hour}, keys, "session: Absolute=-1h0m0s must be above zero"},
		{DefaultConfig(), nil, "session: Keyring is nil"},
		{DefaultConfig(), &crypt.Keyring{}, "session: Keyring: crypt: bad key: the keyring was not made by New"},
		{Config{Idle: time.Minute, Absolute: time.Hour}, keys, `session: driver "" must be set`},
		{Config{Driver: "db", Idle: time.Minute, Absolute: time.Hour}, keys, "session: no driver db: " + testkit.NoDriver("session")},
		{Config{Driver: "test-file", Idle: time.Minute, Absolute: time.Hour}, keys, `session: Dir="" must be set`},
		{Config{Driver: "test-fail", Idle: time.Minute, Absolute: time.Hour}, keys, "session: driver test-fail: boom"},
	} {
		if _, err := New(tt.cfg, tt.keys); err == nil || err.Error() != tt.want {
			t.Errorf("New(%+v) = %v, want %s", tt.cfg, err, tt.want)
		}
	}

	if _, err := NewStore(testCfg, keys, nil); err == nil || err.Error() != "session: Store is nil" {
		t.Errorf("NewStore(nil) = %v", err)
	}
}

// failDriver is a driver named test-fail whose Open fails.
type failDriver struct{}

// Name returns test-fail.
func (failDriver) Name() string { return "test-fail" }

// Open fails with boom.
func (failDriver) Open(Config) (Store, error) { return nil, errors.New("boom") }

// closeStore is a memStore that counts its Close calls.
type closeStore struct {
	*memStore
	// closed counts the calls.
	closed int
}

// Close counts the call.
func (s *closeStore) Close() error {
	s.closed++
	return nil
}

// closeDriver is a driver named test-close that opens a new closeStore.
type closeDriver struct{}

// Name returns test-close.
func (closeDriver) Name() string { return "test-close" }

// Open returns a new closeStore.
func (closeDriver) Open(Config) (Store, error) { return &closeStore{memStore: newMemStore()}, nil }

// TestNewDriver checks that New opens the driver registered under
// Config.Driver and refuses a name nobody registered.
func TestNewDriver(t *testing.T) {
	// A name nobody registered is ErrNoDriver.
	cfg := testCfg
	cfg.Driver = "test-none"
	if _, err := New(cfg, testkit.Keyring(t)); !errors.Is(err, ErrNoDriver) {
		t.Errorf("New with an unknown driver = %v; want ErrNoDriver", err)
	}

	// A registered name opens that driver's store.
	cfg.Driver = "test-close"
	m, err := New(cfg, testkit.Keyring(t))
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := m.store.(*closeStore); !ok {
		t.Errorf("store = %T; want the test-close driver's store", m.store)
	}
}

// TestRegister checks that the registry lists the registered names, sorted, and
// that a second driver under a taken name panics.
func TestRegister(t *testing.T) {
	names := testkit.Imported("session")
	if !slices.IsSorted(names) || !slices.Contains(names, "test-cookie") || !slices.Contains(names, "test-close") {
		t.Errorf("Drivers = %q; want the test drivers, sorted", names)
	}

	defer func() {
		if recover() == nil {
			t.Error("Register under a taken name did not panic")
		}
	}()

	Register(cookieDriver{})
}

// TestClose checks that Close closes a store New opened, and leaves the
// cookie driver and a store given to NewStore alone.
func TestClose(t *testing.T) {
	cfg := testCfg
	cfg.Driver = "test-close"
	m, err := New(cfg, testkit.Keyring(t))
	if err != nil {
		t.Fatal(err)
	}

	s := m.store.(*closeStore)

	if err := m.Close(); err != nil || s.closed != 1 {
		t.Errorf("Close = %v, closed %d times; want once", err, s.closed)
	}

	// The app closes a store it gave to NewStore.
	given := &closeStore{memStore: newMemStore()}
	for _, m := range []*Manager{cookieManager(t), first(NewStore(testCfg, testkit.Keyring(t), given))} {
		if err := m.Close(); err != nil {
			t.Errorf("Close = %v", err)
		}
	}

	if given.closed != 0 {
		t.Errorf("Close closed a NewStore store %d times", given.closed)
	}
}

func TestNewStoreChecks(t *testing.T) {
	if _, err := NewStore(testCfg, testkit.Keyring(t), nil); err == nil {
		t.Error("NewStore with a nil store = nil error")
	}

	if _, err := NewStore(testCfg, nil, newMemStore()); err == nil {
		t.Error("NewStore with nil keys = nil error")
	}

	// The driver name does not matter to NewStore.
	cfg := testCfg
	cfg.Driver = "anything"
	if m, err := NewStore(cfg, testkit.Keyring(t), newMemStore()); err != nil || m.store == nil {
		t.Errorf("NewStore = %v, %v", m, err)
	}
}

func TestFromWithoutMiddleware(t *testing.T) {
	if s := From(httptest.NewRequest("GET", "/", nil)); s != nil {
		t.Errorf("From = %v; want nil", s)
	}
}

func TestAnonymousGetSetsNoCookie(t *testing.T) {
	for name, m := range map[string]*Manager{"cookie": cookieManager(t), "file": first(fileManager(t))} {
		t.Run(name, func(t *testing.T) {
			h := newRouter(t, m, kv)
			rec := send(h, "GET", "/get?k=user", "")
			if rec.Body.String() != "<none>" || len(setCookies(rec)) != 0 {
				t.Errorf("got %q, Set-Cookie %q; want <none> and no cookie", rec.Body, setCookies(rec))
			}

			// A 404 through the global middleware sets none either.
			if rec := send(h, "GET", "/missing", ""); rec.Code != 404 || len(setCookies(rec)) != 0 {
				t.Errorf("404: %d, Set-Cookie %q", rec.Code, setCookies(rec))
			}
		})
	}
}

func TestCookieAttributes(t *testing.T) {
	for name, m := range map[string]*Manager{"cookie": cookieManager(t), "file": first(fileManager(t))} {
		t.Run(name, func(t *testing.T) {
			rec := send(newRouter(t, m, kv), "PUT", "/put?k=user&v=7", "")
			cookieValue(t, rec)

			// Parse it as a client would.
			c := rec.Result().Cookies()[0]
			if c.Name != "__Host-session" || c.Path != "/" || c.Domain != "" || !c.HttpOnly || !c.Secure ||
				c.SameSite != http.SameSiteLaxMode || c.MaxAge != 0 || !c.Expires.IsZero() {
				t.Errorf("cookie = %+v", c)
			}
		})
	}
}

func TestPutGetDelete(t *testing.T) {
	for name, m := range map[string]*Manager{"cookie": cookieManager(t), "file": first(fileManager(t))} {
		t.Run(name, func(t *testing.T) {
			h := newRouter(t, m, func(r *web.Router) {
				kv(r)
				r.Handle("DELETE /del", func(w http.ResponseWriter, req *http.Request) error {
					From(req).Delete(req.URL.Query().Get("k"))
					return nil
				})
			})

			c := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
			if got := get(t, h, c, "user"); got != "7" {
				t.Fatalf("user = %q; want 7", got)
			}

			// Deleting a key that is not there changes nothing.
			if rec := send(h, "DELETE", "/del?k=other", c); len(setCookies(rec)) != 0 {
				t.Errorf("Delete of a missing key set %q", setCookies(rec))
			}

			// Deleting the key saves the session without it.
			c = cookieValue(t, send(h, "DELETE", "/del?k=user", c))
			if got := get(t, h, c, "user"); got != "<none>" {
				t.Errorf("user after Delete = %q", got)
			}
		})
	}
}

func TestDeleteOnNewSessionSetsNoCookie(t *testing.T) {
	h := newRouter(t, cookieManager(t), func(r *web.Router) {
		r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
			From(req).Delete("nothing")
			return nil
		})
	})

	if rec := send(h, "POST", "/x", ""); len(setCookies(rec)) != 0 {
		t.Errorf("Set-Cookie = %q", setCookies(rec))
	}
}

func TestTouchAndIdle(t *testing.T) {
	for name, m := range map[string]*Manager{"cookie": cookieManager(t), "file": first(fileManager(t))} {
		t.Run(name, func(t *testing.T) {
			c := testkit.FakeClock(t, &now)
			h := newRouter(t, m, kv)
			v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))

			// A read within touchEvery sets no cookie.
			c.Add(touchEvery - time.Second)
			if rec := send(h, "GET", "/get?k=user", v); rec.Body.String() != "7" || len(setCookies(rec)) != 0 {
				t.Errorf("early read: %q, Set-Cookie %q", rec.Body, setCookies(rec))
			}

			// At touchEvery a read saves again to push the idle clock.
			c.Add(time.Second)
			touched := cookieValue(t, send(h, "GET", "/get?k=user", v))

			// A cookie driver cookie ends Idle after its own save. (A file
			// driver cookie names the same record as the touched one.)
			c.Add(m.idle - time.Second)
			if name == "cookie" {
				if got := get(t, h, v, "user"); got != "<none>" {
					t.Errorf("old cookie past idle = %q; want <none>", got)
				}
			}

			// One second before Idle from the touch it is still there, and is
			// saved again.
			rec := send(h, "GET", "/get?k=user", touched)
			if rec.Body.String() != "7" {
				t.Fatalf("a second before idle = %q; want 7", rec.Body)
			}

			touched = cookieValue(t, rec)

			// Idle after the last save it is gone, and no cookie is set.
			c.Add(m.idle)
			rec = send(h, "GET", "/get?k=user", touched)
			if rec.Body.String() != "<none>" || len(setCookies(rec)) != 0 {
				t.Errorf("at idle: %q, Set-Cookie %q; want <none> and no cookie", rec.Body, setCookies(rec))
			}
		})
	}
}

func TestAbsoluteTimeout(t *testing.T) {
	for name, m := range map[string]*Manager{"cookie": cookieManager(t), "file": first(fileManager(t))} {
		t.Run(name, func(t *testing.T) {
			c := testkit.FakeClock(t, &now)
			h := newRouter(t, m, kv)
			v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))

			// Keep the session busy until a second before Absolute.
			for range m.absolute/(10*time.Minute) - 1 {
				c.Add(10 * time.Minute)
				if rec := send(h, "GET", "/get?k=user", v); rec.Body.String() == "7" {
					v = cookieValue(t, rec)
				} else {
					t.Fatalf("lost at %v", c.T)
				}
			}

			c.Add(10*time.Minute - time.Second)
			rec := send(h, "GET", "/get?k=user", v)
			if rec.Body.String() != "7" {
				t.Fatalf("a second before absolute = %q", rec.Body)
			}

			v = cookieValue(t, rec)

			// At Absolute it ends, however fresh its idle clock.
			c.Add(time.Second)
			if got := get(t, h, v, "user"); got != "<none>" {
				t.Errorf("at absolute = %q; want <none>", got)
			}
		})
	}
}

func TestRenewRestartsAbsolute(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	m := cookieManager(t)
	h := newRouter(t, m, kv)
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))

	// Keep it busy until 20 minutes before Absolute, then renew.
	for range m.absolute/(20*time.Minute) - 1 {
		c.Add(20 * time.Minute)
		v = cookieValue(t, send(h, "GET", "/get?k=user", v))
	}

	v = cookieValue(t, send(h, "POST", "/renew", v))

	// Past the first start's Absolute it lives on, with its data.
	c.Add(25 * time.Minute)
	if got := get(t, h, v, "user"); got != "7" {
		t.Errorf("after renew = %q; want 7", got)
	}
}

func TestRenewFileDriver(t *testing.T) {
	m, dir := fileManager(t)
	h := newRouter(t, m, kv)
	old := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
	oldID := records(t, dir)

	// Renew makes a new ID with the same data and leaves a marker to it
	// under the old one.
	renewed := cookieValue(t, send(h, "POST", "/renew", old))
	newID := sessionRecords(t, dir)
	if len(oldID) != 1 || len(newID) != 1 || oldID[0] == newID[0] {
		t.Fatalf("sessions before %v, after %v; want one each, different", oldID, newID)
	}

	if target, ok := markerAt(t, dir, oldID[0]); !ok || target != newID[0] {
		t.Errorf("old ID holds %q, %v; want a marker to the new ID", target, ok)
	}

	if got := get(t, h, renewed, "user"); got != "7" {
		t.Errorf("renewed = %q; want 7", got)
	}

	// The old cookie now loads an empty session.
	if got := get(t, h, old, "user"); got != "<none>" {
		t.Errorf("old cookie after renew = %q; want <none>", got)
	}
}

func TestRenewCookieDriverChangesCookie(t *testing.T) {
	h := newRouter(t, cookieManager(t), kv)
	old := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
	renewed := cookieValue(t, send(h, "POST", "/renew", old))
	if renewed == old {
		t.Error("Renew kept the cookie value")
	}

	if got := get(t, h, renewed, "user"); got != "7" {
		t.Errorf("renewed = %q; want 7", got)
	}
}

func TestRenewNewSession(t *testing.T) {
	m, dir := fileManager(t)
	h := newRouter(t, m, kv)
	v := cookieValue(t, send(h, "POST", "/renew", ""))
	if len(records(t, dir)) != 1 || get(t, h, v, "user") != "<none>" {
		t.Error("Renew on a new session did not save an empty one")
	}
}

func TestDestroy(t *testing.T) {
	for name, m := range map[string]*Manager{"cookie": cookieManager(t), "file": first(fileManager(t))} {
		t.Run(name, func(t *testing.T) {
			h := newRouter(t, m, kv)
			v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))

			// Destroy sends the expired cookie.
			rec := send(h, "POST", "/destroy", v)
			if got := setCookies(rec); len(got) != 1 || got[0] != cookieExpired {
				t.Fatalf("Set-Cookie = %q; want %q", got, cookieExpired)
			}

			c := rec.Result().Cookies()[0]
			if c.MaxAge >= 0 || c.Value != "" || !c.Secure || !c.HttpOnly || c.Path != "/" {
				t.Errorf("expired cookie = %+v", c)
			}

			// A file session's record is gone, so the old cookie is empty.
			if name == "file" {
				if got := get(t, h, v, "user"); got != "<none>" {
					t.Errorf("old cookie after destroy = %q", got)
				}
			}
		})
	}
}

func TestDestroyFileDeletesRecord(t *testing.T) {
	m, dir := fileManager(t)
	h := newRouter(t, m, kv)
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
	send(h, "POST", "/destroy", v)
	if got := records(t, dir); len(got) != 0 {
		t.Errorf("records after destroy = %v", got)
	}
}

func TestDestroyThenPut(t *testing.T) {
	m, dir := fileManager(t)
	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("POST /logout", func(w http.ResponseWriter, req *http.Request) error {
			s := From(req)
			s.Destroy()
			s.Flash("status", "Logged out.")

			return nil
		})
		r.Handle("GET /status", func(w http.ResponseWriter, req *http.Request) error {
			v, _ := From(req).Flashed("status")
			_, err := io.WriteString(w, v)

			return err
		})
	})

	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
	before := records(t, dir)

	// Destroy then Flash starts a new session with a new ID.
	fresh := cookieValue(t, send(h, "POST", "/logout", v))
	after := records(t, dir)
	if len(after) != 1 || after[0] == before[0] {
		t.Fatalf("records before %v, after %v", before, after)
	}

	if rec := send(h, "GET", "/status", fresh); rec.Body.String() != "Logged out." {
		t.Errorf("status = %q", rec.Body)
	}

	if got := get(t, h, fresh, "user"); got != "<none>" {
		t.Errorf("user in the new session = %q", got)
	}

	if got := get(t, h, v, "user"); got != "<none>" {
		t.Errorf("old cookie = %q", got)
	}
}

func TestRenewAfterDestroy(t *testing.T) {
	h := newRouter(t, cookieManager(t), func(r *web.Router) {
		r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
			s := From(req)
			s.Put("a", "1")
			s.Destroy()
			s.Renew()

			return nil
		})
	})

	v := cookieValue(t, send(h, "POST", "/x", ""))
	if v == "" {
		t.Error("empty cookie value")
	}
}

func TestFlash(t *testing.T) {
	h := newRouter(t, cookieManager(t), func(r *web.Router) {
		kv(r)
		r.Handle("POST /save", func(w http.ResponseWriter, req *http.Request) error {
			From(req).Flash("status", "Saved.")
			http.Redirect(w, req, "/settings", http.StatusSeeOther)

			return nil
		})
		r.Handle("GET /settings", func(w http.ResponseWriter, req *http.Request) error {
			v, ok := From(req).Flashed("status")
			if !ok {
				v = "<none>"
			}

			_, err := io.WriteString(w, v)

			return err
		})
	})

	// The flash reaches the next request once.
	rec := send(h, "POST", "/save", "")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /save = %d", rec.Code)
	}

	v := cookieValue(t, rec)
	rec = send(h, "GET", "/settings", v)
	if rec.Body.String() != "Saved." {
		t.Fatalf("first read = %q", rec.Body)
	}

	v2 := cookieValue(t, rec)
	if rec := send(h, "GET", "/settings", v2); rec.Body.String() != "<none>" {
		t.Errorf("second read = %q; want <none>", rec.Body)
	}

	// The cookie from before the read still holds it: a cookie store keeps
	// no server state (see TestReplayAfterDestroy for the file driver).
	if rec := send(h, "GET", "/settings", v); rec.Body.String() != "Saved." {
		t.Errorf("replayed read = %q", rec.Body)
	}

	// A flash nobody reads on the next request is gone after it.
	v = cookieValue(t, send(h, "POST", "/save", ""))
	rec = send(h, "GET", "/get?k=x", v)
	v = cookieValue(t, rec)
	if rec := send(h, "GET", "/settings", v); rec.Body.String() != "<none>" {
		t.Errorf("flash two requests later = %q; want <none>", rec.Body)
	}
}

func TestFlashSameRequest(t *testing.T) {
	m := cookieManager(t)
	h := newRouter(t, m, func(r *web.Router) {
		r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
			s := From(req)
			s.Flash("status", "now")
			v, ok := s.Flashed("status")
			if _, again := s.Flashed("status"); !ok || again || v != "now" {
				t.Errorf("Flashed = %q, %v, then %v", v, ok, again)
			}

			if _, ok := s.Flashed("missing"); ok {
				t.Error("Flashed(missing) = true")
			}

			return nil
		})
	})

	// A flash read in the request that set it is not saved.
	rec := send(h, "POST", "/x", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}

	v := cookieValue(t, rec)
	b, err := m.keys.Decrypt(purposeData, v)
	if err != nil {
		t.Fatal(err)
	}

	d, err := decode(b)
	if err != nil || len(d.flash) != 0 {
		t.Errorf("saved flash = %v, %v; want none", d, err)
	}
}

func TestFlashErrors(t *testing.T) {
	h := newRouter(t, cookieManager(t), func(r *web.Router) {
		r.Handle("POST /signup", func(w http.ResponseWriter, req *http.Request) error {
			var v validate.Errors
			v.Check("email", validate.Required(""))
			v.Check("user.name", validate.MinLen("a", 3))
			From(req).FlashErrors(v.Err(), map[string]string{"email": "", "user.name": "a"})
			http.Redirect(w, req, "/signup", http.StatusSeeOther)

			return nil
		})
		r.Handle("GET /signup", func(w http.ResponseWriter, req *http.Request) error {
			s := From(req)
			errs, old := s.Errors(), s.Old()
			again, oldAgain := s.Errors(), s.Old()
			if again == nil || oldAgain == nil || len(again)+len(oldAgain) != 0 {
				t.Errorf("second read = %v, %v; want empty maps", again, oldAgain)
			}

			_, err := io.WriteString(w, errs["email"]+"|"+errs["user.name"]+"|"+old["email"]+"|"+old["user.name"]+"|"+string(rune('0'+len(errs)+len(old))))

			return err
		})
	})

	v := cookieValue(t, send(h, "POST", "/signup", ""))
	rec := send(h, "GET", "/signup", v)
	want := validate.Required("") + "|" + validate.MinLen("a", 3) + "||a|4"
	if rec.Body.String() != want {
		t.Errorf("got %q; want %q", rec.Body, want)
	}

	// Read once: the next request has none.
	rec = send(h, "GET", "/signup", cookieValue(t, rec))
	if rec.Body.String() != "||||0" {
		t.Errorf("after the read = %q", rec.Body)
	}
}

func TestFlashErrorsShapes(t *testing.T) {
	h := newRouter(t, cookieManager(t), func(r *web.Router) {
		r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
			s := From(req)

			// An earlier call is replaced.
			s.FlashErrors(&problem.Fields{List: []problem.Field{{Path: []string{"old"}, Detail: "gone"}}}, map[string]string{"gone": "x"})

			// The first detail of a field wins; a wrapped Fields is found.
			f := &problem.Fields{List: []problem.Field{
				{Path: []string{"email"}, Detail: "first"},
				{Path: []string{"email"}, Detail: "second"},
			}}
			s.FlashErrors(errors.Join(errors.New("wrapped"), f), nil)
			if got := s.Errors(); len(got) != 1 || got["email"] != "first" {
				t.Errorf("Errors = %v", got)
			}

			if got := s.Old(); len(got) != 0 {
				t.Errorf("Old = %v; want none", got)
			}

			// An error without fields keeps the old input only.
			s.FlashErrors(errors.New("plain"), map[string]string{"name": "Ann"})
			if errs, old := s.Errors(), s.Old(); len(errs) != 0 || old["name"] != "Ann" {
				t.Errorf("plain error: %v, %v", errs, old)
			}

			// A nil *Fields is no fields.
			var nf *problem.Fields
			s.FlashErrors(nf, nil)
			if got := s.Errors(); len(got) != 0 {
				t.Errorf("nil Fields: %v", got)
			}

			return nil
		})
	})

	if rec := send(h, "POST", "/x", ""); rec.Code != http.StatusOK {
		t.Errorf("status %d", rec.Code)
	}
}

func TestTooLarge(t *testing.T) {
	big := strings.Repeat("x", MaxCookie)
	tests := map[string]web.Handler{
		"at WriteHeader": func(w http.ResponseWriter, r *http.Request) error {
			From(r).Put("big", big)
			http.Redirect(w, r, "/next", http.StatusSeeOther)

			return nil
		},
		"at Write": func(w http.ResponseWriter, r *http.Request) error {
			From(r).Put("big", big)
			w.Header().Set("Location", "/leak")
			_, err := io.WriteString(w, "body")
			if !errors.Is(err, ErrTooLarge) {
				t.Errorf("Write error = %v", err)
			}

			return err
		},
		"at Write, error ignored": func(w http.ResponseWriter, r *http.Request) error {
			From(r).Put("big", big)
			w.Header().Set("Location", "/leak")
			io.WriteString(w, "body")
			w.WriteHeader(http.StatusTeapot)

			return nil
		},
		"at Flush": func(w http.ResponseWriter, r *http.Request) error {
			From(r).Put("big", big)
			w.Header().Set("Location", "/leak")
			http.NewResponseController(w).Flush()
			io.WriteString(w, "body")

			return nil
		},
		"after the handler": func(w http.ResponseWriter, r *http.Request) error {
			From(r).Put("big", big)
			w.Header().Set("Location", "/leak")

			return nil
		},
		"after a classed handler error": func(w http.ResponseWriter, r *http.Request) error {
			From(r).Put("big", big)
			w.Header().Set("Location", "/leak")

			return problem.New(problem.Invalid, "bad input")
		},
	}

	for name, handler := range tests {
		t.Run(name, func(t *testing.T) {
			logger, buf := logBuffer(t)
			r, err := web.New(web.DefaultConfig(), logger)
			if err != nil {
				t.Fatal(err)
			}

			m := cookieManager(t)
			r.Use(m.Middleware)
			r.Handle("POST /x", handler)

			rec := send(r, "POST", "/x", "")
			if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"status":500`) {
				t.Errorf("got %d %s; want the 500 problem", rec.Code, rec.Body)
			}

			if h := rec.Result().Header; h.Get("Location") != "" || len(h.Values("Set-Cookie")) != 0 || strings.Contains(rec.Body.String(), "body") {
				t.Errorf("leaked Location %q, Set-Cookie %q, body %q", h.Get("Location"), h.Values("Set-Cookie"), rec.Body)
			}

			// Headers set before the middleware stay.
			if rec.Result().Header.Get(web.RequestIDHeader) == "" {
				t.Error("lost the request id header")
			}

			if !strings.Contains(buf.String(), "session: too large: cookie over 4096 bytes") {
				t.Errorf("log = %s", buf)
			}
		})
	}
}

func TestSaveErrorKeepsHandlerText(t *testing.T) {
	e := saveFailed(ErrTooLarge, problem.New(problem.Invalid, "bad input"))
	if !errors.Is(e, ErrTooLarge) || errors.Is(e, problem.Invalid) {
		t.Error("saveFailed must wrap the save error only")
	}

	if got := e.Error(); got != "session: too large; handler: bad input" {
		t.Errorf("Error = %q", got)
	}

	if got := saveFailed(ErrTooLarge, nil).Error(); got != ErrTooLarge.Error() {
		t.Errorf("Error = %q", got)
	}

	if got := saveFailed(ErrTooLarge, ErrTooLarge).Error(); got != ErrTooLarge.Error() {
		t.Errorf("Error = %q", got)
	}
}

func TestCookieCap(t *testing.T) {
	m := cookieManager(t)

	// Every payload size either fits in MaxCookie or fails with ErrTooLarge,
	// and the switch happens once.
	failed := false
	for n := 2900; n < 3100; n++ {
		line, err := m.cookie(purposeData, make([]byte, n))
		switch {
		case err == nil && len(line) > MaxCookie:
			t.Fatalf("size %d: line of %d bytes", n, len(line))
		case err == nil && failed:
			t.Fatalf("size %d fits after a smaller one failed", n)
		case err != nil && !errors.Is(err, ErrTooLarge):
			t.Fatalf("size %d: %v", n, err)
		case err != nil:
			failed = true
		}
	}

	if !failed {
		t.Fatal("no size failed")
	}

	// A payload crypt would refuse is too large too.
	if _, err := m.cookie(purposeData, make([]byte, crypt.MaxText)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("huge payload: %v", err)
	}

	// A crypt failure is not reported as too large.
	bad := &Manager{keys: &crypt.Keyring{}}
	if _, err := bad.cookie(purposeData, []byte("x")); !errors.Is(err, crypt.ErrKey) || errors.Is(err, ErrTooLarge) {
		t.Errorf("bad keyring: %v", err)
	}
}

func TestBiggestCookieFits(t *testing.T) {
	m := cookieManager(t)
	h := newRouter(t, m, kv)

	// Find the largest value that saves, and check the line and the round
	// trip.
	lo, hi := 0, MaxCookie
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if rec := send(h, "PUT", "/put?k=k&v="+strings.Repeat("v", mid), ""); rec.Code == http.StatusOK {
			lo = mid
		} else {
			hi = mid - 1
		}
	}

	rec := send(h, "PUT", "/put?k=k&v="+strings.Repeat("v", lo), "")
	line := setCookies(rec)[0]
	if len(line) > MaxCookie || len(line) < MaxCookie-4 {
		t.Errorf("biggest line is %d bytes; want within 4 of %d", len(line), MaxCookie)
	}

	if got := get(t, h, cookieValue(t, rec), "k"); len(got) != lo {
		t.Errorf("round trip lost data: %d of %d", len(got), lo)
	}
}

func TestBadCookies(t *testing.T) {
	cm := cookieManager(t)
	fm, _ := fileManager(t)
	other := cookieManager(t)

	good := cookieValue(t, send(newRouter(t, cm, kv), "PUT", "/put?k=user&v=7", ""))
	goodFile := cookieValue(t, send(newRouter(t, fm, kv), "PUT", "/put?k=user&v=7", ""))
	otherKey := cookieValue(t, send(newRouter(t, other, kv), "PUT", "/put?k=user&v=7", ""))

	// Values that decrypt but hold the wrong thing.
	badData, _ := cm.keys.Encrypt(purposeData, []byte("junk"))
	badID, _ := fm.keys.Encrypt(purposeID, []byte("../../etc/passwd"))
	unknownID, _ := fm.keys.Encrypt(purposeID, []byte(newID()))

	flip := []byte(good)
	flip[len(flip)/2] ^= 1

	tests := []struct {
		name   string
		m      *Manager
		cookie string
	}{
		{"tampered", cm, string(flip)},
		{"truncated", cm, good[:len(good)-1]},
		{"empty", cm, ""},
		{"oversized", cm, strings.Repeat("A", MaxCookie+1)},
		{"other app key", cm, otherKey},
		{"file cookie to the cookie driver", cm, goodFile},
		{"cookie driver value to the file driver", fm, good},
		{"bad data", cm, badData},
		{"bad id", fm, badID},
		{"unknown id", fm, unknownID},
		{"tampered file cookie", fm, goodFile[:len(goodFile)-2]},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := send(newRouter(t, tt.m, kv), "GET", "/get?k=user", tt.cookie)
			if rec.Code != http.StatusOK || rec.Body.String() != "<none>" || len(setCookies(rec)) != 0 {
				t.Errorf("got %d %q, Set-Cookie %q; want an empty session", rec.Code, rec.Body, setCookies(rec))
			}
		})
	}
}

func TestReplayAfterDestroy(t *testing.T) {
	m, _ := fileManager(t)
	h := newRouter(t, m, kv)
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
	send(h, "POST", "/destroy", v)

	// The old cookie loads an empty session, and a write gets a new ID.
	rec := send(h, "PUT", "/put?k=x&v=1", v)
	if fresh := cookieValue(t, rec); fresh == v {
		t.Error("write after destroy reused the cookie")
	}

	if got := get(t, h, v, "user"); got != "<none>" {
		t.Errorf("replayed cookie = %q", got)
	}
}

func TestNestedMiddleware(t *testing.T) {
	m := cookieManager(t)
	h := newRouter(t, m, func(r *web.Router) {
		g := r.Group("/g", m.Middleware)
		g.Handle("PUT /put", func(w http.ResponseWriter, req *http.Request) error {
			From(req).Put("a", "1")
			return nil
		}, m.Middleware)
	})

	if got := setCookies(send(h, "PUT", "/g/put", "")); len(got) != 1 {
		t.Errorf("Set-Cookie = %q; want one", got)
	}
}

func TestRouteLevelMiddleware(t *testing.T) {
	m := cookieManager(t)
	logger, _ := log.NewWriter(log.DefaultConfig(), io.Discard)
	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	r.Handle("PUT /put", func(w http.ResponseWriter, req *http.Request) error {
		From(req).Put("a", "1")
		return nil
	}, m.Middleware)
	r.Handle("GET /plain", func(w http.ResponseWriter, req *http.Request) error {
		if From(req) != nil {
			t.Error("session on a route without the middleware")
		}

		return nil
	})

	if got := setCookies(send(r, "PUT", "/put", "")); len(got) != 1 {
		t.Errorf("Set-Cookie = %q", got)
	}

	send(r, "GET", "/plain", "")
}

func TestErrorResponseCarriesCookie(t *testing.T) {
	// A handler error after a change still saves, so web's error response
	// carries the cookie.
	h := newRouter(t, cookieManager(t), func(r *web.Router) {
		r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
			From(req).Put("a", "1")
			return problem.New(problem.Invalid, "bad")
		})
	})

	rec := send(h, "POST", "/x", "")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("status %d", rec.Code)
	}

	cookieValue(t, rec)
}

func TestUnwrap(t *testing.T) {
	h := newRouter(t, cookieManager(t), func(r *web.Router) {
		r.Handle("GET /x", func(w http.ResponseWriter, req *http.Request) error {
			u, ok := w.(interface{ Unwrap() http.ResponseWriter })
			if !ok || u.Unwrap() == nil {
				t.Error("writer has no Unwrap")
			}

			// The response controller reaches the server's writer.
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("Flush: %v", err)
			}

			return nil
		})
	})

	if rec := send(h, "GET", "/x", ""); !rec.Flushed {
		t.Error("not flushed")
	}
}

func TestStoreErrors(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name  string
		setup func(s *memStore)
		steps func(t *testing.T, h http.Handler, v string) int
	}{
		{"load", func(s *memStore) { s.loadErr = boom }, func(t *testing.T, h http.Handler, v string) int {
			return send(h, "GET", "/get?k=user", v).Code
		}},
		{"save", func(s *memStore) { s.saveErr = boom }, func(t *testing.T, h http.Handler, v string) int {
			return send(h, "PUT", "/put?k=a&v=1", v).Code
		}},
		{"marker at renew", func(s *memStore) { s.markerErr = boom }, func(t *testing.T, h http.Handler, v string) int {
			return send(h, "POST", "/renew", v).Code
		}},
		{"delete at destroy", func(s *memStore) { s.deleteErr = boom }, func(t *testing.T, h http.Handler, v string) int {
			return send(h, "POST", "/destroy", v).Code
		}},
		{"delete of a bad record", func(s *memStore) {
			s.deleteErr = boom
			for id := range s.m {
				s.m[id] = []byte("junk")
			}
		}, func(t *testing.T, h http.Handler, v string) int {
			return send(h, "GET", "/get?k=user", v).Code
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newMemStore()
			m, err := NewStore(testCfg, testkit.Keyring(t), s)
			if err != nil {
				t.Fatal(err)
			}

			h := newRouter(t, m, kv)
			v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
			tt.setup(s)
			if code := tt.steps(t, h, v); code != http.StatusInternalServerError {
				t.Errorf("status = %d; want 500", code)
			}
		})
	}
}

func TestStoreExpiredDeleteError(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	h := newRouter(t, m, kv)
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))

	// An expired session's record is deleted at load; a failure is a 500.
	c.Add(m.idle)
	s.deleteErr = errors.New("boom")
	if rec := send(h, "GET", "/get?k=user", v); rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d; want 500", rec.Code)
	}

	// Without the failure the record goes.
	s.deleteErr = nil
	if got := get(t, h, v, "user"); got != "<none>" || len(s.m) != 0 {
		t.Errorf("got %q, %d records", got, len(s.m))
	}
}

func TestStoreBadRecordDeleted(t *testing.T) {
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	h := newRouter(t, m, kv)
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
	for id := range s.m {
		s.m[id] = []byte("junk")
	}

	if got := get(t, h, v, "user"); got != "<none>" || len(s.m) != 0 {
		t.Errorf("got %q, %d records; want an empty session and no record", got, len(s.m))
	}
}

func TestStoreExpiryPassed(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	h := newRouter(t, m, kv)
	start := c.T
	send(h, "PUT", "/put?k=user&v=7", "")
	if !s.lastExpires.Equal(start.Add(m.idle)) {
		t.Errorf("expires = %v; want start + idle", s.lastExpires)
	}

	// Near Absolute the expiry is the absolute end, not seen + idle.
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
	for range m.absolute/(20*time.Minute) - 1 {
		c.Add(20 * time.Minute)
		v = cookieValue(t, send(h, "PUT", "/put?k=n&v=1", v))
	}

	c.Add(15 * time.Minute)
	send(h, "PUT", "/put?k=n&v=2", v)
	if want := start.Add(m.absolute); !s.lastExpires.Equal(want) {
		t.Errorf("expires = %v; want %v", s.lastExpires, want)
	}
}

func TestConcurrentRequests(t *testing.T) {
	for name, m := range map[string]*Manager{"cookie": cookieManager(t), "file": first(fileManager(t))} {
		t.Run(name, func(t *testing.T) {
			h := newRouter(t, m, kv)
			v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
			var wg sync.WaitGroup
			for i := range 20 {
				wg.Go(func() {
					if i%2 == 0 {
						send(h, "PUT", "/put?k=n&v=x", v)
						return
					}

					if got := send(h, "GET", "/get?k=user", v).Body.String(); got != "7" {
						t.Errorf("concurrent read = %q", got)
					}
				})
			}

			wg.Wait()
		})
	}
}

func TestConcurrentSessionUse(t *testing.T) {
	h := newRouter(t, cookieManager(t), func(r *web.Router) {
		r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
			s := From(req)
			var wg sync.WaitGroup
			for i := range 8 {
				wg.Go(func() {
					k := string(rune('a' + i))
					s.Put(k, k)
					s.Get(k)
					s.Flash(k, k)
					s.Flashed(k)
					s.FlashErrors(nil, map[string]string{k: k})
					s.Errors()
					s.Old()
					s.Delete(k)
				})
			}

			// Writing while they run saves under the same lock.
			io.WriteString(w, "ok")
			wg.Wait()

			return nil
		})
	})

	if rec := send(h, "POST", "/x", ""); rec.Code != http.StatusOK {
		t.Errorf("status %d", rec.Code)
	}
}

func TestRealServer(t *testing.T) {
	// A TLS test server on 127.0.0.1 with a cookie jar, as a browser.
	m := cookieManager(t)
	srv := httptest.NewTLSServer(newRouter(t, m, kv))
	defer srv.Close()

	client := srv.Client()
	jar, err := newJar()
	if err != nil {
		t.Fatal(err)
	}

	client.Jar = jar
	do := func(method, path string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}

		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)

		return string(b)
	}

	do("PUT", "/put?k=user&v=7")
	if got := do("GET", "/get?k=user"); got != "7" {
		t.Errorf("user = %q", got)
	}

	do("POST", "/destroy")
	if got := do("GET", "/get?k=user"); got != "<none>" {
		t.Errorf("user after destroy = %q", got)
	}
}

func TestExpiredFileRecordDeleted(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	m, dir := fileManager(t)
	h := newRouter(t, m, kv)
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))

	// An expired session loads empty, and its record goes at once.
	c.Add(m.idle)
	if got := get(t, h, v, "user"); got != "<none>" {
		t.Errorf("expired = %q", got)
	}

	if got := records(t, dir); len(got) != 0 {
		t.Errorf("records = %v; want none", got)
	}
}

func TestNestedMiddlewareOtherManager(t *testing.T) {
	outer, inner := cookieManager(t), cookieManager(t)
	called := false
	h := newRouter(t, outer, func(r *web.Router) {
		r.Handle("PUT /put", func(w http.ResponseWriter, req *http.Request) error {
			called = true
			From(req).Put("a", "1")

			return nil
		}, inner.Middleware)
	})

	rec := send(h, "PUT", "/put", "")
	if rec.Code != http.StatusInternalServerError || called || len(setCookies(rec)) != 0 {
		t.Errorf("status %d, handler called %v, Set-Cookie %q; want 500 without the handler", rec.Code, called, setCookies(rec))
	}
}

func TestShortIdleKeepsActiveSession(t *testing.T) {
	for _, driver := range []string{"cookie", "file"} {
		t.Run(driver, func(t *testing.T) {
			c := testkit.FakeClock(t, &now)
			cfg := testCfg
			cfg.Driver, cfg.Dir, cfg.Idle = "test-"+driver, filepath.Join(t.TempDir(), "s"), 30*time.Second
			m, err := New(cfg, testkit.Keyring(t))
			if err != nil {
				t.Fatal(err)
			}

			// A read every 20 seconds, under an Idle of 30, keeps the session:
			// each read is past Idle/2, so it pushes the idle clock.
			h := newRouter(t, m, kv)
			v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
			for i := range 10 {
				c.Add(20 * time.Second)
				rec := send(h, "GET", "/get?k=user", v)
				if rec.Body.String() != "7" {
					t.Fatalf("read %d at +%ds = %q; want 7", i, 20*(i+1), rec.Body)
				}

				v = cookieValue(t, rec)
			}

			// Idle without a read still ends it.
			c.Add(30 * time.Second)
			if got := get(t, h, v, "user"); got != "<none>" {
				t.Errorf("after idle = %q", got)
			}
		})
	}
}

// fieldsErr is a validate error for the email field.
var fieldsErr = problem.Fields{List: []problem.Field{{Path: []string{"email"}, Detail: "bad"}}}

func TestRenewDestroyBeforeWrite(t *testing.T) {
	h := newRouter(t, cookieManager(t), func(r *web.Router) {
		r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
			s := From(req)
			if err := s.Renew(); err != nil {
				t.Errorf("Renew = %v", err)
			}

			if err := s.Destroy(); err != nil {
				t.Errorf("Destroy = %v", err)
			}

			return nil
		})
	})

	if rec := send(h, "POST", "/x", ""); rec.Code != http.StatusOK {
		t.Errorf("status %d", rec.Code)
	}
}

func TestRenewDestroyAfterWrite(t *testing.T) {
	for name, m := range managers(t) {
		for _, op := range []string{"renew", "destroy"} {
			t.Run(name+"/"+op, func(t *testing.T) {
				logger, buf := logBuffer(t)
				r, err := web.New(web.DefaultConfig(), logger)
				if err != nil {
					t.Fatal(err)
				}

				r.Use(m.Middleware)
				kv(r)

				var opErr error
				r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
					io.WriteString(w, "Goodbye")
					s := From(req)
					if op == "renew" {
						opErr = s.Renew()
					} else {
						opErr = s.Destroy()
					}

					return nil
				})

				v := cookieValue(t, send(r, "PUT", "/put?k=user&v=7", ""))
				rec := send(r, "POST", "/x", v)

				// The op says it did nothing, and nothing changed.
				if !errors.Is(opErr, ErrSent) {
					t.Errorf("%s = %v; want ErrSent", op, opErr)
				}

				if rec.Body.String() != "Goodbye" || len(setCookies(rec)) != 0 {
					t.Errorf("response %q, Set-Cookie %q", rec.Body, setCookies(rec))
				}

				// A late Destroy with a store still ends the session on the
				// server (R11b); otherwise nothing changed.
				want := "7"
				if name == "file" && op == "destroy" {
					want = "<none>"
				}

				if got := get(t, r, v, "user"); got != want {
					t.Errorf("session after a late %s = %q; want %q", op, got, want)
				}

				// The middleware reported it, so web logged it.
				if !strings.Contains(buf.String(), ErrSent.Error()) || !strings.Contains(buf.String(), "response_started=true") {
					t.Errorf("log = %s", buf)
				}
			})
		}
	}
}

func TestChangesAfterWriteReported(t *testing.T) {
	changes := map[string]func(s *Session){
		"Put":         func(s *Session) { s.Put("a", "1") },
		"Delete":      func(s *Session) { s.Delete("user") },
		"Flash":       func(s *Session) { s.Flash("f", "x") },
		"FlashErrors": func(s *Session) { s.FlashErrors(nil, map[string]string{"a": "1"}) },
		"Flashed of this request's flash": func(s *Session) {
			s.Flashed("mine")
		},
		"Errors of this request's errors": func(s *Session) {
			s.Errors()
		},
	}

	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			logger, buf := logBuffer(t)
			r, err := web.New(web.DefaultConfig(), logger)
			if err != nil {
				t.Fatal(err)
			}

			m := cookieManager(t)
			r.Use(m.Middleware)
			kv(r)
			r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
				s := From(req)
				s.Flash("mine", "1")
				s.FlashErrors(&fieldsErr, nil)
				w.WriteHeader(http.StatusNoContent)
				change(s)

				return nil
			})

			v := cookieValue(t, send(r, "PUT", "/put?k=user&v=7", ""))
			if rec := send(r, "POST", "/x", v); rec.Code != http.StatusNoContent {
				t.Errorf("status %d", rec.Code)
			}

			if !strings.Contains(buf.String(), "a change after the first write was lost") {
				t.Errorf("log = %s", buf)
			}
		})
	}
}

func TestReadsAfterWriteAreNotChanges(t *testing.T) {
	logger, buf := logBuffer(t)
	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	m := cookieManager(t)
	r.Use(m.Middleware)
	r.Handle("POST /set", func(w http.ResponseWriter, req *http.Request) error {
		s := From(req)
		s.Flash("f", "x")
		s.FlashErrors(&fieldsErr, map[string]string{"a": "1"})

		return nil
	})
	r.Handle("GET /read", func(w http.ResponseWriter, req *http.Request) error {
		w.WriteHeader(http.StatusOK)
		s := From(req)

		// What the request brought was already left out of the save.
		f, _ := s.Flashed("f")
		errs, old := s.Errors(), s.Old()
		s.Delete("missing")
		s.Get("x")
		_, err := io.WriteString(w, f+errs["email"]+old["a"])

		return err
	})

	v := cookieValue(t, send(r, "POST", "/set", ""))
	rec := send(r, "GET", "/read", v)
	if rec.Body.String() != "xbad1" || buf.Len() != 0 {
		t.Errorf("body %q, log %s", rec.Body, buf)
	}
}

func TestHandlerReturnsErrSent(t *testing.T) {
	logger, buf := logBuffer(t)
	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	m := cookieManager(t)
	r.Use(m.Middleware)
	r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
		w.WriteHeader(http.StatusOK)
		return From(req).Destroy()
	})

	send(r, "POST", "/x", "")

	// The handler's ErrSent is logged once, not joined with a second.
	if got := strings.Count(buf.String(), ErrSent.Error()); got != 1 {
		t.Errorf("ErrSent logged %d times: %s", got, buf)
	}
}

func TestDestroyAfterWriteWithStore(t *testing.T) {
	m, dir := fileManager(t)
	var getAfter bool
	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("POST /bye", func(w http.ResponseWriter, req *http.Request) error {
			io.WriteString(w, "Goodbye")
			s := From(req)
			err := s.Destroy()
			_, getAfter = s.Get("user")

			return err
		})
	})

	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
	rec := send(h, "POST", "/bye", v)

	// The record and the data are gone, though no cookie could be sent.
	if len(setCookies(rec)) != 0 || getAfter {
		t.Errorf("Set-Cookie %q, user still readable %v", setCookies(rec), getAfter)
	}

	if got := records(t, dir); len(got) != 0 {
		t.Errorf("records = %v", got)
	}

	if got := get(t, h, v, "user"); got != "<none>" {
		t.Errorf("old cookie after a late destroy = %q", got)
	}
}

func TestDestroyAfterWriteStoreError(t *testing.T) {
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	boom := errors.New("boom")
	var destroyErr error
	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("POST /bye", func(w http.ResponseWriter, req *http.Request) error {
			w.WriteHeader(http.StatusOK)
			s.deleteErr = boom
			destroyErr = From(req).Destroy()

			return nil
		})
	})

	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))
	send(h, "POST", "/bye", v)
	if !errors.Is(destroyErr, ErrSent) || !errors.Is(destroyErr, boom) {
		t.Errorf("Destroy = %v; want ErrSent joined with the store error", destroyErr)
	}
}

func TestDestroyAfterWriteNewStoreSession(t *testing.T) {
	m, dir := fileManager(t)
	var destroyErr error
	h := newRouter(t, m, func(r *web.Router) {
		r.Handle("POST /bye", func(w http.ResponseWriter, req *http.Request) error {
			w.WriteHeader(http.StatusOK)
			destroyErr = From(req).Destroy()

			return nil
		})
	})

	// A session never saved has no record to delete.
	send(h, "POST", "/bye", "")
	if destroyErr != ErrSent || len(records(t, dir)) != 0 {
		t.Errorf("Destroy = %v, records %v", destroyErr, records(t, dir))
	}
}

func TestStoreRecordCap(t *testing.T) {
	m, dir := fileManager(t)
	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("POST /signup", func(w http.ResponseWriter, req *http.Request) error {
			// Put 5 MiB, then redirect back.
			From(req).Put("bio", strings.Repeat("x", 5<<20))
			http.Redirect(w, req, "/signup", http.StatusSeeOther)

			return nil
		})
	})

	// The save fails: 500, no cookie, no Location, and no file on disk.
	rec := send(h, "POST", "/signup", "")
	if rec.Code != http.StatusInternalServerError || len(setCookies(rec)) != 0 || rec.Result().Header.Get("Location") != "" {
		t.Errorf("got %d, Set-Cookie %q, Location %q; want a bare 500", rec.Code, setCookies(rec), rec.Result().Header.Get("Location"))
	}

	if got := records(t, dir); len(got) != 0 {
		t.Errorf("folder holds %d records; want none", len(got))
	}

	// A record just under the cap saves; one just over does not.
	under := cookieValue(t, send(h, "PUT", "/put?k=k&v="+strings.Repeat("v", maxRecord-100), ""))
	if got := get(t, h, under, "k"); len(got) != maxRecord-100 {
		t.Errorf("record under the cap read back %d bytes", len(got))
	}

	if rec := send(h, "PUT", "/put?k=k&v="+strings.Repeat("v", maxRecord), ""); rec.Code != http.StatusInternalServerError {
		t.Errorf("record over the cap: %d", rec.Code)
	}

	for id, b := range folder(t, dir).m {
		if len(b) > maxRecord {
			t.Errorf("%.4s is %d bytes, over the cap", id, len(b))
		}
	}
}

func TestStoreRecordCapError(t *testing.T) {
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	sess := &Session{m: m, ctx: t.Context(), isNew: true, dirty: true}
	sess.data.values = map[string]string{"k": strings.Repeat("v", maxRecord)}
	if err := sess.save(http.Header{}); !errors.Is(err, ErrTooLarge) || !strings.Contains(err.Error(), "record over 16384 bytes") || len(s.m) != 0 {
		t.Errorf("save = %v, %d records", err, len(s.m))
	}
}

func TestHeadersAfterFailedWrite(t *testing.T) {
	h := newRouter(t, cookieManager(t), func(r *web.Router) {
		r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
			// Put more than the cookie holds, write, then set a header.
			From(req).Put("big", strings.Repeat("x", 5000))
			if _, err := io.WriteString(w, "body"); !errors.Is(err, ErrTooLarge) {
				t.Errorf("Write = %v", err)
			}

			w.Header().Set("X-After", "leak")
			w.Header().Set("Location", "/leak")

			return nil
		})
	})

	rec := send(h, "POST", "/x", "")
	hd := rec.Result().Header
	if rec.Code != http.StatusInternalServerError || hd.Get("X-After") != "" || hd.Get("Location") != "" || len(hd.Values("Set-Cookie")) != 0 {
		t.Errorf("got %d with X-After %q, Location %q, Set-Cookie %q", rec.Code, hd.Get("X-After"), hd.Get("Location"), hd.Values("Set-Cookie"))
	}

	if hd.Get(web.RequestIDHeader) == "" {
		t.Error("lost the request id header")
	}
}

// TestDestroyThenPutSaveFails checks that a logout that also writes ends
// the old session even when the new record cannot be saved, such as in a
// full store.
func TestDestroyThenPutSaveFails(t *testing.T) {
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("POST /logout", func(w http.ResponseWriter, req *http.Request) error {
			s := From(req)
			s.Destroy()
			s.Flash("status", "Logged out.")

			return nil
		})
	})
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))

	// The new record fails to save: the logout fails, and the old session
	// is gone all the same.
	s.saveErr = errors.New("store full")
	if rec := send(h, "POST", "/logout", v); rec.Code != http.StatusInternalServerError {
		t.Errorf("logout = %d, want 500", rec.Code)
	}

	s.saveErr = nil
	if got := get(t, h, v, "user"); got != "<none>" {
		t.Errorf("old session after a failed logout save = %q", got)
	}
}

// TestDestroyThenPutDeleteFails checks that a logout that also writes saves
// no new record when the old one cannot be deleted.
func TestDestroyThenPutDeleteFails(t *testing.T) {
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("POST /logout", func(w http.ResponseWriter, req *http.Request) error {
			s := From(req)
			s.Destroy()
			s.Flash("status", "Logged out.")

			return nil
		})
	})
	v := cookieValue(t, send(h, "PUT", "/put?k=user&v=7", ""))

	// The delete fails: the logout fails before any new record.
	s.deleteErr = errors.New("disk")
	if rec := send(h, "POST", "/logout", v); rec.Code != http.StatusInternalServerError || len(setCookies(rec)) != 0 {
		t.Errorf("logout = %d, cookies %v", rec.Code, setCookies(rec))
	}

	if len(s.m) != 1 {
		t.Errorf("records = %d, want the old one only", len(s.m))
	}
}
