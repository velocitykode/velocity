// Package apikeytest is the suite auth/apikey passes on both db engines.
// Only the drivers' tests import it.
package apikeytest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"hash/crc32"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/apikey"
	"go.vel.build/velocity/auth/token"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/dbhook"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	_ "go.vel.build/velocity/storage/local"
	"go.vel.build/velocity/web"
	"go.vel.build/velocity/webtest"
)

// Open returns the URL of a new, empty database for one test.
type Open func(t testing.TB) string

// Run runs the suite, each test as a subtest, on the databases open names.
// Its tests listen to events and change os.Args, so none runs in parallel.
func Run(t *testing.T, open Open) {
	s := newSuite(t, open)
	for name, test := range map[string]func(t testing.TB){
		"Table":      s.testTable,
		"TableClash": s.testTableClash,
		"Kinds":      s.testKinds,
		"InRequest":  s.testInRequest,
		"Refused":    s.testRefused,
		"LastUsed":   s.testLastUsed,
		"WriteFails": s.testWriteFails,
		"DBError":    s.testDBError,
		"List":       s.testList,
		"Revoke":     s.testRevoke,
		"Live":       s.testLive,
		"Scope":      s.testScope,
		"First":      s.testFirst,
		"Concurrent": s.testConcurrent,
	} {
		t.Run(name, func(t *testing.T) { test(t) })
	}
}

// newSuite writes the table's migration files once, through apikey table,
// for the tests to migrate each database with.
func newSuite(t testing.TB, open Open) *suite {
	dir := t.TempDir()
	if err := command(t, "", "apikey", "table", "--dir", dir); err != nil {
		t.Fatal(err)
	}

	return &suite{open: open, dir: dir}
}

// suite holds what each test opens its database with.
type suite struct {
	// open names a new database.
	open Open
	// dir holds the table's migration files.
	dir string
}

// buffer is a log destination many goroutines write to.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// Write adds p.
func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.b.Write(p)
}

// String returns what was written.
func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.b.String()
}

// env is one test's database, keys and app.
type env struct {
	// d is the database, with the table.
	d *db.DB
	// keys are the keys on d.
	keys *apikey.Keys
	// r is the app, logging JSON lines to logs.
	r      *web.Router
	logs   *buffer
	logger *log.Logger
}

// setup opens a new database with the table, keys on cfg, and the app:
//
//	GET  /who      the key's user, caller and key id (keys, Required)
//	POST /keys     makes a key for u1 inside the request (shared token admin)
//	POST /revoke   revokes the key ?id of u1 inside the request
//	GET  /write    needs scope orders:write
//	GET  /need     auth.Need of orders:read and orders:write
//	GET  /first    keys, then the shared token "shared-0123456789abcdef0123456789abcdef" as api
func (s *suite) setup(t testing.TB, cfg apikey.Config) *env {
	t.Helper()
	e := &env{d: s.migrated(t), logs: &buffer{}}
	e.r, e.logger = testkit.LoggedRouter(t, e.logs)

	var err error
	if e.keys, err = apikey.Open(t.Context(), appOn(t, e.logger, apptest.Fields("APIKey", cfg), e.d)); err != nil {
		t.Fatal(err)
	}

	e.r.Handle("GET /who", e.who, auth.Middleware(e.keys), auth.Required)
	admin := auth.Middleware(token.New(config.NewSecret("admin-secret-0123456789abcdef0123456789abcdef"), "admin"))
	e.r.Handle("POST /keys", func(w http.ResponseWriter, r *http.Request) error {
		_, plain, err := e.keys.Create(r.Context(), e.d, "u1", apikey.Options{Name: "made in a request"})
		if err != nil {
			return err
		}

		return web.JSON(w, map[string]string{"key": plain})
	}, admin, auth.Required)
	e.r.Handle("POST /revoke", func(w http.ResponseWriter, r *http.Request) error {
		return e.keys.Revoke(r.Context(), "u1", r.URL.Query().Get("id"))
	}, admin, auth.Required)
	e.r.Handle("GET /write", e.who, auth.Middleware(e.keys), auth.Required, apikey.Scope("orders:write"))
	e.r.Handle("GET /need", func(w http.ResponseWriter, r *http.Request) error {
		if err := auth.Need(r.Context(), "orders:read", "orders:write"); err != nil {
			return err
		}

		return e.who(w, r)
	}, auth.Middleware(e.keys), auth.Required)
	e.r.Handle("GET /first", e.who, auth.Middleware(auth.First(e.keys, token.New(config.NewSecret("shared-0123456789abcdef0123456789abcdef"), "api"))), auth.Required)

	return e
}

// migrated returns a new database with the table, closed when t ends.
func (s *suite) migrated(t testing.TB) *db.DB {
	t.Helper()
	d := s.openDB(t, s.open(t))
	if _, err := db.Migrate(t.Context(), d, os.DirFS(s.dir)); err != nil {
		t.Fatal(err)
	}

	return d
}

// openDB opens url, closed when t ends.
func (s *suite) openDB(t testing.TB, url string) *db.DB {
	t.Helper()
	dbs := db.DefaultConfig()
	dbs.URL = config.NewSecret(url)
	d, err := dbhook.Open.(func(context.Context, db.Config) (*db.DB, error))(t.Context(), dbs)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { d.Close() })

	return d
}

// appOn returns an app whose config declares fields, on the database d,
// logging to l.
func appOn(t testing.TB, l *log.Logger, fields map[string]any, d *db.DB) *velocity.App {
	t.Helper()
	app := apptest.New(t, l, fields)
	app.DB = d

	return app
}

// who is what GET /who answers.
type who struct {
	User   string
	Caller auth.Caller
	KeyID  string
	Scopes []string
}

// who answers the request's user, caller and key, and logs a "hit" line.
func (e *env) who(w http.ResponseWriter, r *http.Request) error {
	e.logger.Info(r.Context(), "hit")
	user, _ := auth.User(r)
	key, _ := apikey.From(r)

	return web.JSON(w, who{User: user, Caller: auth.CallerOf(r), KeyID: key.ID, Scopes: key.Scopes})
}

// create makes a key for user with o, failing t on an error.
func (e *env) create(t testing.TB, user string, o apikey.Options) (apikey.Key, string) {
	t.Helper()
	key, plain, err := e.keys.Create(t.Context(), e.d, user, o)
	if err != nil {
		t.Fatal(err)
	}

	return key, plain
}

// get sends GET path with the key as its Bearer token.
func (e *env) get(t testing.TB, path, key string) *webtest.Response {
	t.Helper()

	return webtest.New(t, e.r).Bearer(key).Get(path)
}

// lines returns the log lines whose msg is msg.
func (e *env) lines(msg string) []map[string]any {
	var out []map[string]any
	for line := range strings.SplitSeq(e.logs.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["msg"] == msg {
			out = append(out, m)
		}
	}

	return out
}

// lastUsed returns the key's last_used_at, nil for none.
func (e *env) lastUsed(t testing.TB, id string) *time.Time {
	t.Helper()
	rows, err := db.Query[*time.Time](t.Context(), e.d, `SELECT last_used_at FROM api_keys WHERE id = $1`, id)
	if err != nil || len(rows) != 1 {
		t.Fatalf("last_used_at of %s: %v, %d rows", id, err, len(rows))
	}

	return rows[0]
}

// testConfig is the keys' settings in the tests.
var testConfig = apikey.Config{Prefix: "shop", LastUsed: time.Minute}

// command runs ./shop with args on a new app with the apikey commands on
// the database url names; an empty url names none.
func command(t testing.TB, url string, args ...string) error {
	t.Helper()
	cfg := struct {
		LogStack      []string
		LogFile       string
		CacheDriver   string
		StorageDriver string
		StorageDir    string
		DBURL         config.Secret
	}{[]string{"file"}, filepath.Join(t.TempDir(), "app.log"), "memory", "local", t.TempDir(), config.NewSecret(url)}

	app, err := velocity.New(t.Context(), cfg)
	if err != nil {
		return err
	}

	app.Commands(apikey.Commands()...)

	// Run it as the program.
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = append([]string{"shop"}, args...)

	return app.Run(t.Context())
}

// testTable checks apikey table writes the two files once, and then says
// they are all there.
func (s *suite) testTable(t testing.TB) {
	files, err := os.ReadDir(s.dir)
	if err != nil || len(files) != 2 || files[0].Name() != "0001_api_keys_1.postgres.sql" || files[1].Name() != "0001_api_keys_1.sqlite.sql" {
		t.Fatalf("files %v, %v", files, err)
	}

	if err := command(t, "", "apikey", "table", "--dir", s.dir); err != nil {
		t.Fatalf("second apikey table = %v", err)
	}

	if again, _ := os.ReadDir(s.dir); len(again) != 2 {
		t.Fatalf("second apikey table wrote: %v", again)
	}

	// A folder that is not there.
	if err := command(t, "", "apikey", "table", "--dir", filepath.Join(s.dir, "none")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("apikey table into no folder = %v", err)
	}
}

// testTableClash checks apikey table refuses a database whose api_keys
// table the app made itself, and writes for one auth/apikey made or none.
func (s *suite) testTableClash(t testing.TB) {
	// The app's own api_keys table: refused, nothing written.
	url := s.open(t)
	d := s.openDB(t, url)
	if _, err := db.Exec(t.Context(), d, `CREATE TABLE api_keys (id INTEGER PRIMARY KEY, label TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := command(t, url, "apikey", "table", "--dir", dir); err == nil || !strings.HasPrefix(err.Error(), "apikey table: this database already has a table named api_keys that auth/apikey did not make") {
		t.Fatalf("apikey table on the app's api_keys = %v", err)
	}

	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Fatalf("apikey table wrote %d files", len(files))
	}

	// auth/apikey's own table, and none at all: written.
	for _, url := range []string{s.migratedURL(t), s.open(t)} {
		dir := t.TempDir()
		err := command(t, url, "apikey", "table", "--dir", dir)
		if files, _ := os.ReadDir(dir); err != nil || len(files) != 2 {
			t.Fatalf("apikey table = %v, %v", files, err)
		}
	}

	// A database it cannot open.
	if err := command(t, "nope://x", "apikey", "table", "--dir", t.TempDir()); !errors.Is(err, db.ErrNoDriver) {
		t.Fatalf("apikey table on nope = %v", err)
	}
}

// migratedURL returns the URL of a new database with the table.
func (s *suite) migratedURL(t testing.TB) string {
	t.Helper()
	url := s.open(t)
	if _, err := db.Migrate(t.Context(), s.openDB(t, url), os.DirFS(s.dir)); err != nil {
		t.Fatal(err)
	}

	return url
}

// testKinds checks a user, a service and an agent key each let in their
// user, name their caller on the request and every log line, and carry
// their scopes; Create's events name no caller outside a request.
func (s *suite) testKinds(t testing.TB) {
	var created testkit.Got[apikey.KeyCreated]
	stop := testkit.Events(t, created.Listener())
	e := s.setup(t, testConfig)

	expires := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		user string
		o    apikey.Options
		want auth.Caller
		line map[string]any
	}{
		{"u1", apikey.Options{Name: "laptop", Scopes: []string{"orders:read"}, Expires: expires}, auth.Caller{Kind: "user", ID: "u1"}, map[string]any{"caller": "user:u1"}},
		{"svc", apikey.Options{Kind: apikey.Service, Name: "billing"}, auth.Caller{Kind: "service", ID: "svc"}, map[string]any{"caller": "service:svc"}},
		{"u1", apikey.Options{Kind: apikey.Agent, Name: "triage", Actor: "triage-bot"}, auth.Caller{Kind: "agent", ID: "triage-bot", For: "u1"}, map[string]any{"caller": "agent:triage-bot", "for": "u1"}},
	} {
		key, plain := e.create(t, tc.user, tc.o)
		badExpiry := !tc.o.Expires.IsZero() && !key.ExpiresAt.Equal(tc.o.Expires.UTC().Truncate(time.Microsecond))
		if !strings.HasPrefix(plain, "shop_k_"+key.ID+"_") || key.UserID != tc.user || key.Kind != apikey.Kind(tc.want.Kind) || key.CreatedAt.IsZero() || badExpiry {
			t.Fatalf("Create = %+v, %q; want ExpiresAt %v", key, plain, tc.o.Expires)
		}

		// The key's expiry is recorded for the request, so a stream it
		// opens ends when the key does.
		req := bearer(t, plain)
		ctx, expiry := authctx.Expiring(req.Context())
		if user, err := e.keys.Authenticate(req.WithContext(ctx)); user != tc.user || err != nil {
			t.Fatalf("Authenticate = %q, %v", user, err)
		}

		if !expiry().Equal(key.ExpiresAt) {
			t.Fatalf("recorded expiry %v, want %v", expiry(), key.ExpiresAt)
		}

		// The request and its log line name the caller.
		var got who
		e.get(t, "/who", plain).Status(http.StatusOK).JSON(&got)
		tc.want.Via = "apikey:" + key.ID
		hits := e.lines("hit")
		line := hits[len(hits)-1]
		tc.line["via"] = tc.want.Via
		logged := true
		for k, v := range tc.line {
			logged = logged && line[k] == v
		}

		if got.User != tc.user || got.Caller != tc.want || got.KeyID != key.ID || strings.Join(got.Scopes, " ") != strings.Join(tc.o.Scopes, " ") || !logged {
			t.Fatalf("who = %+v, log line %v; want caller %+v, line %v", got, line, tc.want, tc.line)
		}
	}

	// A refused Create tells no one.
	_, _, err := e.keys.Create(t.Context(), e.d, "", apikey.Options{Name: "x"})
	stop()

	got := created.List()
	if len(got) != 3 || got[2].Kind != apikey.Agent || got[2].Actor != "triage-bot" || got[2].UserID != "u1" || got[0].By != (auth.Caller{}) || !errors.Is(err, apikey.ErrUser) {
		t.Fatalf("created %+v; Create with no user = %v", got, err)
	}
}

// testInRequest checks a key made and revoked inside a request names the
// request's caller as By, and works until it is revoked.
func (s *suite) testInRequest(t testing.TB) {
	var created testkit.Got[apikey.KeyCreated]
	var revoked testkit.Got[apikey.KeyRevoked]
	stop := testkit.Events(t, created.Listener(), revoked.Listener())
	e := s.setup(t, testConfig)

	var made map[string]string
	webtest.New(t, e.r).Bearer("admin-secret-0123456789abcdef0123456789abcdef").PostJSON("/keys", nil).Status(http.StatusOK).JSON(&made)
	var got who
	e.get(t, "/who", made["key"]).Status(http.StatusOK).JSON(&got)

	webtest.New(t, e.r).Bearer("admin-secret-0123456789abcdef0123456789abcdef").PostJSON("/revoke?id="+got.KeyID, nil).Status(http.StatusOK)
	e.get(t, "/who", made["key"]).Status(http.StatusUnauthorized)
	webtest.New(t, e.r).Bearer("admin-secret-0123456789abcdef0123456789abcdef").PostJSON("/revoke?id="+got.KeyID, nil).Status(http.StatusNotFound)
	stop()

	admin := auth.Caller{Kind: "user", ID: "admin", Via: "bearer"}
	if c := created.List(); len(c) != 1 || c[0].By != admin || c[0].KeyID != got.KeyID {
		t.Fatalf("created %+v", c)
	}

	if r := revoked.List(); len(r) != 1 || r[0].By != admin || r[0].KeyID != got.KeyID || r[0].UserID != "u1" {
		t.Fatalf("revoked %+v", r)
	}
}

// testRefused checks each refused key gets 401 with the invalid_token
// challenge and a KeyRefused with its reason, and that a Bearer token that
// is not a key under the prefix gets none.
func (s *suite) testRefused(t testing.TB) {
	var refused testkit.Got[apikey.KeyRefused]
	stop := testkit.Events(t, refused.Listener())
	e := s.setup(t, testConfig)
	key, plain := e.create(t, "u1", apikey.Options{Name: "k"})
	expiring, plainExpiring := e.create(t, "u1", apikey.Options{Name: "soon", Expires: time.Now().Add(time.Hour)})
	if _, err := db.Exec(t.Context(), e.d, `UPDATE api_keys SET expires_at = $1 WHERE id = $2`, time.Now().Add(-time.Second), expiring.ID); err != nil {
		t.Fatal(err)
	}

	head := len("shop_k_")
	unknown := sum("shop_k_" + strings.Repeat("A", 16) + plain[head+16:len(plain)-8])
	wrong := sum(plain[:head+17] + strings.Repeat("A", 26))
	for _, tc := range []struct {
		name, key string
	}{
		{"other prefix", "other_k_" + plain[head:]},
		{"malformed", "shop_k_short"},
		{"checksum", plain[:len(plain)-1] + flip(plain[len(plain)-1])},
		{"unknown", unknown},
		{"secret", wrong},
		{"expired", plainExpiring},
	} {
		e.get(t, "/who", tc.key).Status(http.StatusUnauthorized).HeaderIs("WWW-Authenticate", `Bearer error="invalid_token"`)
	}

	stop()
	want := []apikey.KeyRefused{
		{Reason: "malformed"},
		{Reason: "checksum"},
		{KeyID: strings.Repeat("A", 16), Reason: "unknown"},
		{KeyID: key.ID, Reason: "secret"},
		{KeyID: expiring.ID, Reason: "expired"},
	}
	if got := refused.List(); len(got) != len(want) {
		t.Fatalf("refused %+v", got)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("refused[%d] = %+v, want %+v", i, got[i], want[i])
			}
		}
	}
}

// sum returns body with its checksum, a key that parses.
func sum(body string) string {
	v := crc32.ChecksumIEEE([]byte(body))
	var b [7]byte
	for i := 6; i >= 0; i-- {
		b[i] = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"[v&31]
		v >>= 5
	}

	return body + "_" + string(b[:])
}

// flip returns another base32 character than c.
func flip(c byte) string {
	if c == 'A' {
		return "B"
	}

	return "A"
}

// testLastUsed checks the first use writes last_used_at, the in-memory
// window skips the next inside it, the SQL condition skips a row another
// process wrote inside it, a tiny window writes every use, and 0 never
// writes.
func (s *suite) testLastUsed(t testing.TB) {
	e := s.setup(t, testConfig)
	key, plain := e.create(t, "u1", apikey.Options{Name: "k"})
	if e.lastUsed(t, key.ID) != nil {
		t.Fatal("a new key has a last use")
	}

	// The first use writes it.
	e.get(t, "/who", plain).Status(http.StatusOK)
	first := e.lastUsed(t, key.ID)
	if first == nil {
		t.Fatal("first use not written")
	}

	// Cleared behind the window's back, the next use inside the window
	// writes nothing: the window is in memory.
	if _, err := db.Exec(t.Context(), e.d, `UPDATE api_keys SET last_used_at = NULL WHERE id = $1`, key.ID); err != nil {
		t.Fatal(err)
	}

	e.get(t, "/who", plain).Status(http.StatusOK)
	if e.lastUsed(t, key.ID) != nil {
		t.Fatal("use inside the window written")
	}

	// Another process's keys, with a fresh window: the SQL skips the row
	// written inside the window.
	if _, err := db.Exec(t.Context(), e.d, `UPDATE api_keys SET last_used_at = $1 WHERE id = $2`, *first, key.ID); err != nil {
		t.Fatal(err)
	}

	other := s.keysOn(t, e, apikey.Config{Prefix: "shop", LastUsed: time.Hour})
	if _, err := other.Identify(bearer(t, plain)); err != nil {
		t.Fatal(err)
	}

	if got := e.lastUsed(t, key.ID); got == nil || !got.Equal(*first) {
		t.Fatalf("last use %v, want %v kept", got, first)
	}

	// A window of a nanosecond writes each use.
	tiny := s.keysOn(t, e, apikey.Config{Prefix: "shop", LastUsed: time.Nanosecond})
	if _, err := tiny.Identify(bearer(t, plain)); err != nil {
		t.Fatal(err)
	}

	if got := e.lastUsed(t, key.ID); got == nil || !got.After(*first) {
		t.Fatalf("last use %v, want after %v", got, first)
	}

	// No window: never written.
	off := s.keysOn(t, e, apikey.Config{Prefix: "shop"})
	key2, plain2 := e.create(t, "u1", apikey.Options{Name: "k2"})
	if _, err := off.Identify(bearer(t, plain2)); err != nil || e.lastUsed(t, key2.ID) != nil {
		t.Fatalf("LastUsed 0 wrote a use: %v", err)
	}
}

// keysOn returns other keys on e's database with cfg.
func (s *suite) keysOn(t testing.TB, e *env, cfg apikey.Config) *apikey.Keys {
	t.Helper()
	k, err := apikey.Open(t.Context(), appOn(t, e.logger, apptest.Fields("APIKey", cfg), e.d))
	if err != nil {
		t.Fatal(err)
	}

	return k
}

// bearer returns a request that sends key as its Bearer token.
func bearer(t testing.TB, key string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", "/", nil)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Authorization", "Bearer "+key)

	return req
}

// guard refuses the statements that start with any of its prefixes, while
// on.
type guard struct {
	mu       sync.Mutex
	prefixes []string
}

// set refuses statements starting with prefixes; none refuses none.
func (g *guard) set(prefixes ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.prefixes = prefixes
}

// listener returns the Before listener that refuses the guarded statements.
func (g *guard) listener() event.Event {
	return event.Before(func(_ context.Context, st db.Statement) error {
		g.mu.Lock()
		defer g.mu.Unlock()

		for _, p := range g.prefixes {
			if strings.HasPrefix(st.SQL, p) {
				return errors.New("guard: refused")
			}
		}

		return nil
	})
}

// testWriteFails checks a failed last-used write is a warning line with
// the key id, and the request goes on.
func (s *suite) testWriteFails(t testing.TB) {
	var g guard
	testkit.Events(t, g.listener())
	e := s.setup(t, testConfig)
	key, plain := e.create(t, "u1", apikey.Options{Name: "k"})

	g.set("UPDATE api_keys SET last_used_at")
	e.get(t, "/who", plain).Status(http.StatusOK)
	g.set()

	lines := e.lines("apikey: last used not written")
	if len(lines) != 1 || lines[0]["key_id"] != key.ID || lines[0]["error"] != "error" || lines[0]["level"] != "WARN" {
		t.Fatalf("warning lines %v", lines)
	}
}

// testDBError checks a database error fails the lookup with 500, not 401,
// and fails Create, List, Revoke and RevokeAll.
func (s *suite) testDBError(t testing.TB) {
	var g guard
	testkit.Events(t, g.listener())
	e := s.setup(t, testConfig)
	_, plain := e.create(t, "u1", apikey.Options{Name: "k"})

	g.set("SELECT id, user_id", "INSERT INTO api_keys", "DELETE FROM api_keys")
	defer g.set()

	e.get(t, "/who", plain).Status(http.StatusInternalServerError)
	ctx := t.Context()
	errs := []error{
		testkit.ErrOf(e.keys.List(ctx, "u1")),
		testkit.ErrOf(e.keys.Live(ctx, "X")),
		e.keys.Revoke(ctx, "u1", "X"),
		e.keys.RevokeAll(ctx, "u1"),
	}
	_, _, err := e.keys.Create(ctx, e.d, "u1", apikey.Options{Name: "k"})
	errs = append(errs, err)
	for i, err := range errs {
		if err == nil || !strings.Contains(err.Error(), "guard: refused") {
			t.Errorf("call %d = %v", i, err)
		}
	}
}

// testList checks List returns a user's keys and none of another's, with
// what each holds.
func (s *suite) testList(t testing.TB) {
	e := s.setup(t, testConfig)
	a, plain := e.create(t, "u1", apikey.Options{Name: "a", Scopes: []string{"x", "y"}})
	b, _ := e.create(t, "u1", apikey.Options{Kind: apikey.Agent, Name: "b", Actor: "bot", Expires: time.Now().Add(time.Hour)})
	e.create(t, "u2", apikey.Options{Name: "c"})
	e.get(t, "/who", plain).Status(http.StatusOK)

	keys, err := e.keys.List(t.Context(), "u1")
	if err != nil || len(keys) != 2 {
		t.Fatalf("List = %+v, %v", keys, err)
	}

	byID := map[string]apikey.Key{keys[0].ID: keys[0], keys[1].ID: keys[1]}
	ga, gb := byID[a.ID], byID[b.ID]
	if ga.Name != "a" || strings.Join(ga.Scopes, ",") != "x,y" || ga.LastUsedAt.IsZero() || !ga.ExpiresAt.IsZero() || !ga.CreatedAt.Equal(a.CreatedAt) {
		t.Fatalf("listed a = %+v", ga)
	}

	if gb.Kind != apikey.Agent || gb.Actor != "bot" || !gb.LastUsedAt.IsZero() || !gb.ExpiresAt.Equal(b.ExpiresAt) || len(gb.Scopes) != 0 {
		t.Fatalf("listed b = %+v", gb)
	}

	if none, err := e.keys.List(t.Context(), "u3"); err != nil || len(none) != 0 {
		t.Fatalf("List(u3) = %+v, %v", none, err)
	}
}

// testLive checks Live says yes for a working key, with or without an
// expiry, and no for an expired, revoked or unknown one.
func (s *suite) testLive(t testing.TB) {
	e := s.setup(t, testConfig)
	ctx := t.Context()
	a, _ := e.create(t, "u1", apikey.Options{Name: "a"})
	b, _ := e.create(t, "u1", apikey.Options{Name: "b", Expires: time.Now().Add(time.Hour)})
	c, _ := e.create(t, "u1", apikey.Options{Name: "c", Expires: time.Now().Add(time.Hour)})
	if _, err := db.Exec(ctx, e.d, `UPDATE api_keys SET expires_at = $1 WHERE id = $2`, time.Now().Add(-time.Second), c.ID); err != nil {
		t.Fatal(err)
	}

	for id, want := range map[string]bool{a.ID: true, b.ID: true, c.ID: false, "NOPE": false} {
		if live, err := e.keys.Live(ctx, id); err != nil || live != want {
			t.Errorf("Live(%s) = %v, %v; want %v", id, live, err, want)
		}
	}

	if err := e.keys.Revoke(ctx, "u1", a.ID); err != nil {
		t.Fatal(err)
	}

	if live, err := e.keys.Live(ctx, a.ID); err != nil || live {
		t.Errorf("Live after Revoke = %v, %v", live, err)
	}
}

// testRevoke checks Revoke deletes only the user's own key, and RevokeAll
// every key of the user with an event each.
func (s *suite) testRevoke(t testing.TB) {
	var revoked testkit.Got[apikey.KeyRevoked]
	stop := testkit.Events(t, revoked.Listener())
	e := s.setup(t, testConfig)
	a, plainA := e.create(t, "u1", apikey.Options{Name: "a"})
	_, plainB := e.create(t, "u1", apikey.Options{Name: "b"})
	_, plainC := e.create(t, "u2", apikey.Options{Name: "c"})

	// Another user's key is not found, and still works.
	if err := e.keys.Revoke(t.Context(), "u2", a.ID); !errors.Is(err, apikey.ErrNotFound) {
		t.Fatalf("Revoke of another's key = %v", err)
	}

	e.get(t, "/who", plainA).Status(http.StatusOK)

	// RevokeAll ends both of u1's keys, not u2's.
	if err := e.keys.RevokeAll(t.Context(), "u1"); err != nil {
		t.Fatal(err)
	}

	e.get(t, "/who", plainA).Status(http.StatusUnauthorized)
	e.get(t, "/who", plainB).Status(http.StatusUnauthorized)
	e.get(t, "/who", plainC).Status(http.StatusOK)
	stop()

	if got := revoked.List(); len(got) != 2 || got[0].UserID != "u1" || got[1].UserID != "u1" {
		t.Fatalf("revoked %+v", got)
	}
}

// testScope checks a key without the route's scope gets 403 with the
// insufficient_scope challenge, and one with it gets in, through Scope and
// through auth.Need.
func (s *suite) testScope(t testing.TB) {
	e := s.setup(t, testConfig)
	_, read := e.create(t, "u1", apikey.Options{Name: "r", Scopes: []string{"orders:read"}})
	_, write := e.create(t, "u1", apikey.Options{Name: "w", Scopes: []string{"orders:read", "orders:write"}})
	_, none := e.create(t, "u1", apikey.Options{Name: "n"})

	e.get(t, "/write", read).Status(http.StatusForbidden).HeaderIs("WWW-Authenticate", `Bearer error="insufficient_scope", scope="orders:write"`)
	e.get(t, "/write", none).Status(http.StatusForbidden)
	e.get(t, "/write", write).Status(http.StatusOK)

	// auth.Need is all-of, and a key with no scopes holds none.
	e.get(t, "/need", read).Status(http.StatusForbidden).HeaderIs("WWW-Authenticate", `Bearer error="insufficient_scope", scope="orders:read orders:write"`)
	e.get(t, "/need", none).Status(http.StatusForbidden)
	e.get(t, "/need", write).Status(http.StatusOK)
}

// testFirst checks auth.First(keys, token): the shared token and a key
// both get in, the shared token makes no KeyRefused, and a bad token is
// one 401.
func (s *suite) testFirst(t testing.TB) {
	var refused testkit.Got[apikey.KeyRefused]
	var rejected testkit.Got[auth.TokenRejected]
	stop := testkit.Events(t, refused.Listener(), rejected.Listener())
	e := s.setup(t, testConfig)
	_, plain := e.create(t, "u1", apikey.Options{Name: "k"})

	var shared, key who
	e.get(t, "/first", "shared-0123456789abcdef0123456789abcdef").Status(http.StatusOK).JSON(&shared)
	e.get(t, "/first", plain).Status(http.StatusOK).JSON(&key)
	if shared.User != "api" || shared.Caller.Via != "bearer" || shared.KeyID != "" || key.User != "u1" || key.KeyID == "" {
		t.Fatalf("shared token: %+v; key: %+v", shared, key)
	}

	e.get(t, "/first", "wrong").Status(http.StatusUnauthorized)
	stop()

	if len(refused.List()) != 0 || len(rejected.List()) != 1 {
		t.Fatalf("refused %+v, rejected %+v", refused.List(), rejected.List())
	}
}

// testConcurrent checks many requests with one key at once all get in.
func (s *suite) testConcurrent(t testing.TB) {
	e := s.setup(t, testConfig)
	_, plain := e.create(t, "u1", apikey.Options{Name: "k"})

	var wg sync.WaitGroup
	codes := make([]int, 20)
	for i := range codes {
		wg.Go(func() {
			req := bearer(t, plain)
			_, err := e.keys.Identify(req)
			if err == nil {
				codes[i] = http.StatusOK
			}
		})
	}

	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("request %d refused", i)
		}
	}
}

// Bench runs the lookup benchmark on the database open names: one key
// checked per call, its last-used write skipped by the window.
func Bench(b *testing.B, open Open) {
	s := newSuite(b, open)
	e := s.setup(b, testConfig)
	_, plain := e.create(b, "u1", apikey.Options{Name: "bench"})
	req := bearer(b, plain)

	for b.Loop() {
		if _, err := e.keys.Identify(req); err != nil {
			b.Fatal(err)
		}
	}
}
