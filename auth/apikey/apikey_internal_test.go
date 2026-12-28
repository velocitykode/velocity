package apikey

import (
	"crypto/rand"
	"errors"
	"hash/crc32"
	"net/http"
	"strings"
	"testing"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/webtest"
)

// TestDefaultConfig checks the one minute window and no prefix.
func TestDefaultConfig(t *testing.T) {
	if cfg := DefaultConfig(); cfg != (Config{LastUsed: time.Minute}) {
		t.Fatalf("DefaultConfig = %+v", cfg)
	}
}

// TestOpenConfig checks Open names every bad setting at once, before it
// touches the database.
func TestOpenConfig(t *testing.T) {
	_, err := Open(t.Context(), nil)
	for _, want := range []string{"the app has no database: set DB_URL", "nil app or app.Log", "Prefix"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Open(nil) = %v, want %q", err, want)
		}
	}

	// Each bad setting of the app's fields is named as the field, with its key.
	app := apptest.New(t, nil, map[string]any{"APIKeyPrefix": "Shop!", "APIKeyLastUsed": -time.Second})
	_, err = Open(t.Context(), app)
	for _, want := range []string{"set DB_URL", "field APIKeyPrefix", "field APIKeyLastUsed"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Open = %v, want %q", err, want)
		}
	}

	// A field of another type is refused.
	if _, err := Open(t.Context(), apptest.New(t, nil, map[string]any{"APIKeyPrefix": 5})); !errors.Is(err, config.ErrDeclaration) || !strings.Contains(err.Error(), "field APIKeyPrefix") {
		t.Errorf("Open with an int APIKeyPrefix = %v", err)
	}

	// An app with no logger is refused too.
	if _, err := Open(t.Context(), &velocity.App{}); err == nil || !strings.Contains(err.Error(), "nil app or app.Log") {
		t.Errorf("Open with no app.Log = %v", err)
	}

	// Each prefix rule.
	for _, p := range []string{"", "a", "abcdefghijklm", "Shop", "sh_p", "sh-p"} {
		if validPrefix(p) {
			t.Errorf("validPrefix(%q) = true", p)
		}
	}

	for _, p := range []string{"ab", "shop", "v2", "abcdefghijkl"} {
		if !validPrefix(p) {
			t.Errorf("validPrefix(%q) = false", p)
		}
	}

	if _, ok := errors.AsType[*config.SettingError](err); !ok {
		t.Errorf("Open = %v, want a SettingError", err)
	}
}

// testKey returns a key under k's prefix with a random id and secret.
func testKey(k *Keys) (key, id, secret string) {
	id, secret = rand.Text()[:idLen], rand.Text()

	return k.format(id, secret), id, secret
}

// TestParse checks parse takes back a key format made, and refuses every
// part that is wrong.
func TestParse(t *testing.T) {
	k := &Keys{prefix: "shop"}
	key, id, secret := testKey(k)
	if len(key) != len("shop")+3+16+1+26+1+7 {
		t.Fatalf("key %q is %d long", key, len(key))
	}

	if gotID, gotSecret, err := k.parse(key); err != nil || gotID != id || gotSecret != secret {
		t.Fatalf("parse = %q, %q, %v", gotID, gotSecret, err)
	}

	// Change one character at a time: each part, each separator.
	head := len("shop_k_")
	for _, tc := range []struct {
		name string
		key  string
		err  error
	}{
		{"short", key[:len(key)-1], errMalformed},
		{"long", key + "A", errMalformed},
		{"first separator", key[:head+16] + "-" + key[head+17:], errMalformed},
		{"second separator", key[:head+43] + "-" + key[head+44:], errMalformed},
		{"id", key[:head] + "a" + key[head+1:], errMalformed},
		{"secret", key[:head+17] + "1" + key[head+18:], errMalformed},
		{"sum", key[:len(key)-1] + "8", errMalformed},
		{"checksum", key[:head] + flip(key[head]) + key[head+1:], errChecksum},
	} {
		if _, _, err := k.parse(tc.key); err != tc.err {
			t.Errorf("%s: parse(%q) = %v, want %v", tc.name, tc.key, err, tc.err)
		}
	}
}

// flip returns another base32 character than c.
func flip(c byte) string {
	if c == 'A' {
		return "B"
	}

	return "A"
}

// TestChecksum checks the 7 characters are the CRC32, high bits first.
func TestChecksum(t *testing.T) {
	for _, s := range []string{"", "shop_k_X", strings.Repeat("Z", 100)} {
		var v uint32
		for _, c := range []byte(checksum(s)) {
			v = v<<5 | uint32(strings.IndexByte(alphabet, c))
		}

		if want := crc32.ChecksumIEEE([]byte(s)); v != want {
			t.Errorf("checksum(%q) = %d, want %d", s, v, want)
		}
	}
}

// TestCheck checks each rule Create applies, and that a good key passes.
func TestCheck(t *testing.T) {
	now := time.Now()
	good := Options{Kind: User, Name: "ci deploy", Scopes: []string{"orders:read", "a!#[]~"}}
	if err := check("u1", good, now); err != nil {
		t.Fatalf("check(good) = %v", err)
	}

	agent := Options{Kind: Agent, Name: "bot", Actor: "triage-bot.v2_A"}
	if err := check("u1", agent, now); err != nil {
		t.Fatalf("check(agent) = %v", err)
	}

	with := func(f func(o *Options)) Options {
		o := good
		f(&o)

		return o
	}

	for _, tc := range []struct {
		name string
		user string
		o    Options
		err  error
	}{
		{"no user", "", good, ErrUser},
		{"long user", strings.Repeat("u", 256), good, ErrUser},
		{"no name", "u1", with(func(o *Options) { o.Name = " " }), ErrName},
		{"long name", "u1", with(func(o *Options) { o.Name = strings.Repeat("n", 101) }), ErrName},
		{"control in name", "u1", with(func(o *Options) { o.Name = "a\nb" }), ErrName},
		{"delete in name", "u1", with(func(o *Options) { o.Name = "a\x7fb" }), ErrName},
		{"kind", "u1", with(func(o *Options) { o.Kind = "robot" }), ErrKind},
		{"agent without actor", "u1", with(func(o *Options) { o.Kind = Agent }), ErrActor},
		{"user with actor", "u1", with(func(o *Options) { o.Actor = "bot" }), ErrActor},
		{"service with actor", "u1", with(func(o *Options) { o.Kind, o.Actor = Service, "bot" }), ErrActor},
		{"actor characters", "u1", with(func(o *Options) { o.Kind, o.Actor = Agent, "bot one" }), ErrActor},
		{"long actor", "u1", with(func(o *Options) { o.Kind, o.Actor = Agent, strings.Repeat("a", 65) }), ErrActor},
		{"empty scope", "u1", with(func(o *Options) { o.Scopes = []string{""} }), ErrScope},
		{"space in scope", "u1", with(func(o *Options) { o.Scopes = []string{"a b"} }), ErrScope},
		{"quote in scope", "u1", with(func(o *Options) { o.Scopes = []string{`a"`} }), ErrScope},
		{"backslash in scope", "u1", with(func(o *Options) { o.Scopes = []string{`a\`} }), ErrScope},
		{"non-ASCII scope", "u1", with(func(o *Options) { o.Scopes = []string{"é"} }), ErrScope},
		{"long scope", "u1", with(func(o *Options) { o.Scopes = []string{strings.Repeat("s", 129)} }), ErrScope},
		{"scope twice", "u1", with(func(o *Options) { o.Scopes = []string{"a", "a"} }), ErrScope},
		{"too many scopes", "u1", with(func(o *Options) { o.Scopes = manyScopes(65) }), ErrScope},
		{"expired", "u1", with(func(o *Options) { o.Expires = now }), ErrExpires},
	} {
		if err := check(tc.user, tc.o, now); err != tc.err {
			t.Errorf("%s: check = %v, want %v", tc.name, err, tc.err)
		}
	}
}

// manyScopes returns n different scopes.
func manyScopes(n int) []string {
	s := make([]string, n)
	for i := range n {
		s[i] = "s" + strings.Repeat("x", i)
	}

	return s
}

// TestWindow checks due marks a key, skips it inside the window, and drops
// the oldest map when the current one fills.
func TestWindow(t *testing.T) {
	w := newWindow(4)
	now := time.Now()
	for _, id := range []string{"a", "b"} {
		if !w.due(id, now, time.Minute) {
			t.Fatalf("first %s not due", id)
		}
	}

	// Inside the window: not due; after it: due again.
	if w.due("a", now.Add(time.Second), time.Minute) || !w.due("a", now.Add(time.Minute), time.Minute) {
		t.Fatal("window")
	}

	// c turns the maps over; b is still known from the previous one.
	w.due("c", now, time.Minute)
	if w.due("b", now, time.Minute) {
		t.Fatal("b due from the previous map")
	}

	// Two more turn over again: the first b is gone, so it is due.
	w.due("d", now, time.Minute)
	w.due("e", now, time.Minute)
	w.due("f", now, time.Minute)
	if !w.due("c", now, time.Minute) {
		t.Fatal("c kept past two turnovers")
	}
}

// keyDriver is an Identifier whose detail is a fixed Key.
type keyDriver struct{ key *Key }

// Challenge returns Bearer.
func (keyDriver) Challenge() string { return "Bearer" }

// Authenticate returns u1.
func (d keyDriver) Authenticate(r *http.Request) (string, error) {
	id, err := d.Identify(r)

	return id.User, err
}

// Identify returns u1 with the key, or no detail when key is nil.
func (d keyDriver) Identify(*http.Request) (auth.Identity, error) {
	id := auth.Identity{User: "u1", Caller: auth.Caller{Kind: auth.KindUser, ID: "u1"}}
	if d.key != nil {
		id.Detail = *d.key
	}

	return id, nil
}

// TestScope checks Scope lets in a user with no key or a key with one of
// the scopes, and answers any other key 403 with the insufficient_scope
// challenge.
func TestScope(t *testing.T) {
	r := testkit.Router(t)
	ok := func(w http.ResponseWriter, _ *http.Request) error { return nil }
	read := &Key{Scopes: []string{"orders:read"}}
	r.Handle("GET /no-key", ok, auth.Middleware(keyDriver{}), Scope("orders:write"))
	r.Handle("GET /has", ok, auth.Middleware(keyDriver{read}), Scope("orders:write", "orders:read"))
	r.Handle("GET /lacks", ok, auth.Middleware(keyDriver{read}), Scope("orders:write", "admin"))

	webtest.New(t, r).Get("/no-key").Status(http.StatusOK)
	webtest.New(t, r).Get("/has").Status(http.StatusOK)
	webtest.New(t, r).Get("/lacks").Status(http.StatusForbidden).HeaderIs("WWW-Authenticate", `Bearer error="insufficient_scope", scope="orders:write admin"`)
}

// TestScopeNoUser checks that Scope answers 401 to a request with no user
// at all, so a route that forgets auth.Required is not open to anyone.
func TestScopeNoUser(t *testing.T) {
	r := testkit.Router(t)
	ok := func(w http.ResponseWriter, _ *http.Request) error { return nil }
	r.Handle("GET /anon", ok, Scope("orders:write"))

	webtest.New(t, r).Get("/anon").Status(http.StatusUnauthorized)
}

// TestScopePanics checks Scope refuses no scopes and a bad one at boot.
func TestScopePanics(t *testing.T) {
	for _, scopes := range [][]string{nil, {"ok", "not ok"}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Scope(%q) did not panic", scopes)
				}
			}()

			Scope(scopes...)
		}()
	}
}

// TestCallerFor checks who acts with each kind of key.
func TestCallerFor(t *testing.T) {
	for _, tc := range []struct {
		key  Key
		want auth.Caller
	}{
		{Key{ID: "K", UserID: "u1", Kind: User}, auth.Caller{Kind: "user", ID: "u1", Via: "apikey:K"}},
		{Key{ID: "K", UserID: "svc", Kind: Service}, auth.Caller{Kind: "service", ID: "svc", Via: "apikey:K"}},
		{Key{ID: "K", UserID: "u1", Kind: Agent, Actor: "bot"}, auth.Caller{Kind: "agent", ID: "bot", For: "u1", Via: "apikey:K"}},
	} {
		if got := callerFor(tc.key); got != tc.want {
			t.Errorf("callerFor(%+v) = %+v", tc.key, got)
		}
	}

	// No request caller outside a request.
	if c := callerOf(t.Context()); c != (auth.Caller{}) {
		t.Errorf("callerOf = %+v", c)
	}

	req, _ := http.NewRequest("GET", "/", nil)
	if _, ok := From(req); ok {
		t.Error("From outside Middleware")
	}
}
