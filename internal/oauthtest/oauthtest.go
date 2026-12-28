// Package oauthtest is the suite the oauth Issuer passes on both db
// engines. Only the drivers' tests import it.
package oauthtest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/token"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/dbhook"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/oauth"
	_ "go.vel.build/velocity/ratelimit/memory"
	_ "go.vel.build/velocity/storage/local"
	"go.vel.build/velocity/web"
	"go.vel.build/velocity/webtest"
)

// The URLs of the suite.
const (
	iss    = "https://app.test"
	mcpURL = "https://app.test/mcp"
	appCB  = "https://client.test/cb"
)

// verifier is the PKCE verifier the suite sends.
var verifier = strings.Repeat("v", 43)

// Open returns the URL of a new, empty database for one test.
type Open func(t testing.TB) string

// Run runs the suite, each test as a subtest, on the databases open names.
// Its tests listen to events and change os.Args, so none runs in parallel.
func Run(t *testing.T, open Open) {
	s := newSuite(t, open)
	for name, test := range map[string]func(t T){
		"Table":      s.testTable,
		"TableClash": s.testTableClash,
		"Flow":       s.testFlow,
		"Codes":      s.testCodes,
		"Refresh":    s.testRefresh,
		"NoGrace":    s.testNoGrace,
		"RevokeURL":  s.testRevokeEndpoint,
		"Clients":    s.testClients,
		"Grants":     s.testGrants,
		"Register":   s.testRegister,
		"Prune":      s.testPrune,
		"DBError":    s.testDBError,
		"Race":       s.testRace,
		"Errors":     s.testErrors,
		"RemoveDoc":  s.testRemoveDocument,
		"Documents":  s.testDocuments,
		"DocLimit":   s.testDocumentLimit,
		"AppPolicy":  s.testAppPolicy,
		"Delegated":  s.testDelegated,
		"TokenRules": s.testTokenRules,
		"Registry":   s.testRegistry,
		"Evicted":    s.testEvicted,
	} {
		t.Run(name, func(t *testing.T) { test(tt{t}) })
	}

	for name, test := range s.connectorTests() {
		t.Run(name, func(t *testing.T) { test(tt{t}) })
	}
}

// T is the part of *testing.T the suite's tests use, so the suite's own
// tests can record its failures.
type T interface {
	testing.TB

	// Bubble runs f in a synctest bubble, with the bubble's T.
	Bubble(f func(t T))
}

// tt is a *testing.T as a T.
type tt struct{ *testing.T }

// Bubble runs f in a synctest bubble.
func (t tt) Bubble(f func(t T)) {
	synctest.Test(t.T, func(t *testing.T) { f(tt{t}) })
}

// newSuite writes the tables' migration files once, through oauth
// issuer-table, for the tests to migrate each database with.
func newSuite(t testing.TB, open Open) *suite {
	dir := t.TempDir()
	for _, cmd := range []string{"issuer-table", "connector-table"} {
		if err := command(t, "", "oauth", cmd, "--dir", dir); err != nil {
			t.Fatal(err)
		}
	}

	return &suite{open: open, dir: dir}
}

// suite holds what each test opens its database with.
type suite struct {
	// open names a new database.
	open Open
	// dir holds the tables' migration files.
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

// seen is what GET /mcp saw.
type seen struct {
	user   string
	caller auth.Caller
	access oauth.Access
}

// env is one test's database, Issuer, Resource and clients.
type env struct {
	d      *db.DB
	svc    *oauth.Service
	router *web.Router
	logs   *buffer
	// user is u1's browser, signed in through the session; docs serves
	// the app's outgoing calls, metadata documents.
	user *webtest.Client
	docs *docServer
	// consent is what the consent page got last, last what /mcp saw.
	consent *oauth.Consent
	last    seen
	// conn and finished are what the Connector's Finish gave last.
	conn     oauth.Connection
	finished error
}

// fields are the app fields of every env.
func fields() map[string]any {
	return map[string]any{
		"RateLimitDriver": "memory", "AppKey": config.NewSecret(crypt.NewKey()),
		"OAuthIssuerURL": iss, "OAuthIssuerKeys": []config.Secret{config.NewSecret(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))},
		"OAuthIssuerResources": []string{mcpURL}, "OAuthIssuerScopes": []string{"apps:read", "apps:write"},
		"OAuthResourceURL": mcpURL, "OAuthResourceIssuer": iss,
	}
}

// setup opens a new database with the tables, and the Issuer and Resource
// on it with fields changed by more:
//
//	GET  /oauth/...  the Issuer, behind a session sign-in
//	POST /approve    Approve with the scopes in grant
//	GET  /mcp        the Resource
func (s *suite) setup(t testing.TB, more map[string]any) *env {
	t.Helper()

	return s.setupOn(t, s.migrated(t), more)
}

// setupOn is setup on the database d, with opts: the app's client reaches
// the app itself at app.test, and other hosts as docs serves them.
func (s *suite) setupOn(t testing.TB, d *db.DB, more map[string]any, opts ...oauth.Option) *env {
	t.Helper()

	// Build the app on the database, its client counting each call.
	e := &env{d: d, logs: &buffer{}}
	var logger *log.Logger
	e.router, logger = testkit.LoggedRouter(t, e.logs)
	app := apptest.New(t, logger, fields(), more)
	app.DB = e.d
	e.docs = &docServer{bodies: map[string]string{}, hits: map[string]int{}, hosts: map[string]http.Handler{"app.test": e.router}}
	c, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, e.docs)
	app.HTTPClient = c

	// Open the roles.
	if err == nil {
		e.svc, err = oauth.Open(t.Context(), app, opts...)
	}

	if err != nil {
		t.Fatal(err)
	}

	// Mount them.
	users := auth.Middleware(signedIn{"u1-secret": "u1", "u2-secret": "u2"})
	e.svc.Issuer.Mount(e.router, func(w http.ResponseWriter, r *http.Request) error {
		e.consent, _ = oauth.ConsentOf(r)
		return nil
	}, users, auth.Required)
	e.router.Handle("POST /approve", func(w http.ResponseWriter, r *http.Request) error {
		return e.svc.Issuer.Approve(w, r, strings.Fields(r.PostFormValue("grant")))
	}, users)
	e.svc.Resource.Mount(e.router)
	e.router.Handle("GET /mcp", func(w http.ResponseWriter, r *http.Request) error {
		user, _ := auth.User(r)
		a, _ := auth.Detail(r).(oauth.Access)
		e.last = seen{user, auth.CallerOf(r), a}
		return nil
	}, auth.Middleware(e.svc.Resource), auth.Required)
	if e.svc.Connector != nil {
		e.mountConnector(users)
	}

	e.user = webtest.New(t, e.router).Bearer("u1-secret")

	return e
}

// migrated returns a new database with the tables, closed when t ends.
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

// command runs ./shop with args on a new app with the oauth commands on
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

	app.Commands(oauth.Commands()...)

	// Run it as the program.
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = append([]string{"shop"}, args...)

	return app.Run(t.Context())
}

// signedIn is a driver of the session's scheme: a Bearer secret names its
// user, and the caller's Via reads session, as the session driver's does.
type signedIn map[string]string

// Challenge returns Session.
func (signedIn) Challenge() string { return "Session" }

// Authenticate returns the user the Bearer secret names.
func (s signedIn) Authenticate(r *http.Request) (string, error) {
	secret, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if user, ok := s[secret]; ok {
		return user, nil
	}

	return "", auth.ErrNoUser
}

// docServer serves metadata documents by URL, a body of redirect:<url>
// as a redirect, and 404 for any other, counting each hit; a host in
// hosts is answered by its handler.
type docServer struct {
	mu     sync.Mutex
	bodies map[string]string
	hits   map[string]int
	hosts  map[string]http.Handler
}

// host answers every request to host with h.
func (d *docServer) host(host string, h http.Handler) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.hosts[host] = h
}

// set serves body at u, an https URL.
func (d *docServer) set(u, body string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.bodies[strings.TrimPrefix(u, "https://")] = body
}

// doc serves a document of a public client id with redirects.
func (d *docServer) doc(id string, redirects ...string) {
	uris, _ := json.Marshal(redirects)
	d.set(id, `{"client_id":"`+id+`","client_name":"Demo","client_uri":"https://client.test","logo_uri":"http://client.test/logo.png","redirect_uris":`+string(uris)+`}`)
}

// count returns the hits of u.
func (d *docServer) count(u string) int {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.hits[strings.TrimPrefix(u, "https://")]
}

// total returns every hit.
func (d *docServer) total() int {
	d.mu.Lock()
	defer d.mu.Unlock()

	n := 0
	for _, v := range d.hits {
		n += v
	}

	return n
}

// ServeHTTP answers r.
func (d *docServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Count it, and hand a host's request to its handler.
	d.mu.Lock()
	k := r.Host + r.URL.Path
	d.hits[k]++
	h, hosted := d.hosts[r.Host]
	body, ok := d.bodies[k]
	d.mu.Unlock()
	if hosted {
		h.ServeHTTP(w, r)
		return
	}

	switch {
	case strings.HasPrefix(body, "redirect:"):
		http.Redirect(w, r, strings.TrimPrefix(body, "redirect:"), http.StatusFound)
	case !ok:
		w.WriteHeader(http.StatusNotFound)
	default:
		w.Write([]byte(body))
	}
}

// client adds a client with id and returns its secret.
func (e *env) client(t testing.TB, id string, confidential bool) string {
	t.Helper()
	_, secret, err := e.svc.Issuer.AddClient(t.Context(), e.d, oauth.ClientSpec{ID: id, Name: "Client " + id, RedirectURIs: []string{appCB}, Confidential: confidential})
	if err != nil {
		t.Fatal(err)
	}

	return secret
}

// s256 returns the S256 challenge of v.
func s256(v string) string {
	sum := sha256.Sum256([]byte(v))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// authPath returns an authorize path for client, its query changed by
// edit.
func authPath(client string, edit func(v url.Values)) string {
	v := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {appCB}, "code_challenge": {s256(verifier)}, "code_challenge_method": {"S256"}, "resource": {mcpURL}, "state": {"st1"}}
	if edit != nil {
		edit(v)
	}

	return "/oauth/authorize?" + v.Encode()
}

// authorize starts the flow for client as u1 and returns the consent.
func (e *env) authorize(t testing.TB, client string) *oauth.Consent {
	t.Helper()
	e.user.Get(authPath(client, nil)).Status(http.StatusOK)

	return e.consent
}

// post sends form to path as c, with Basic id and secret when id is set.
func post(c *webtest.Client, path string, form url.Values, id, secret string) *webtest.Response {
	req := httptest.NewRequest(http.MethodPost, "https://example.test"+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if id != "" {
		req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
	}

	return c.Do(req)
}

// code runs the flow for client as u1, granting scopes, and returns the
// code.
func (e *env) code(t testing.TB, client, scopes string) string {
	t.Helper()
	c := e.authorize(t, client)
	r := post(e.user, "/approve", url.Values{oauth.FormField: {c.Form}, "grant": {scopes}}, "", "").Status(http.StatusSeeOther)
	loc, err := url.Parse(r.Header.Get("Location"))
	if err != nil || loc.Query().Get("state") != "st1" || loc.Query().Get("iss") != iss || !strings.HasPrefix(r.Header.Get("Location"), appCB+"?") {
		t.Fatalf("Location %q", r.Header.Get("Location"))
	}

	return loc.Query().Get("code")
}

// tokens is a token endpoint answer.
type tokens struct {
	Access    string `json:"access_token"`
	Type      string `json:"token_type"`
	ExpiresIn int    `json:"expires_in"`
	Refresh   string `json:"refresh_token"`
	Scope     string `json:"scope"`
	Error     string `json:"error"`
}

// token posts form to the token endpoint, with Basic id and secret when
// id is set, and returns the status and answer.
func (e *env) token(t testing.TB, form url.Values, id, secret string) (int, tokens) {
	t.Helper()
	r := post(webtest.New(t, e.router), "/oauth/token", form, id, secret)
	var tk tokens
	if err := json.Unmarshal([]byte(r.Body), &tk); err != nil {
		t.Fatalf("token answer %d %q", r.Code, r.Body)
	}

	return r.Code, tk
}

// redeem trades code as public client and returns the tokens.
func (e *env) redeem(t testing.TB, client, code string) tokens {
	t.Helper()
	status, tk := e.token(t, url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code}, "redirect_uri": {appCB}, "code_verifier": {verifier}}, "", "")
	if status != http.StatusOK || tk.Access == "" || tk.Refresh == "" || tk.Type != "Bearer" {
		t.Fatalf("redeem = %d %+v", status, tk)
	}

	return tk
}

// refresh trades a refresh token as public client.
func (e *env) refresh(t testing.TB, client, rt string, more url.Values) (int, tokens) {
	t.Helper()
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {rt}}
	maps.Copy(form, more)

	return e.token(t, form, "", "")
}

// wantError fails t unless the answer is status with code.
func wantError(t testing.TB, what string, status int, tk tokens, wantStatus int, code string) {
	t.Helper()
	if status != wantStatus || tk.Error != code {
		t.Errorf("%s = %d %q, want %d %q", what, status, tk.Error, wantStatus, code)
	}
}

// grantOf returns the one grant of u1.
func (e *env) grantOf(t testing.TB) oauth.Grant {
	t.Helper()
	grants, err := e.svc.Issuer.Grants(t.Context(), "u1")
	if err != nil || len(grants) != 1 {
		t.Fatalf("grants %+v, %v", grants, err)
	}

	return grants[0]
}

// testTable checks issuer-table writes the four files once, then says
// they are all there, and fails on a folder that is not there.
func (s *suite) testTable(t T) {
	files, _ := os.ReadDir(s.dir)
	var names []string
	for _, f := range files {
		names = append(names, f.Name())
	}

	want := []string{"0001_oauth_clients_1.postgres.sql", "0001_oauth_clients_1.sqlite.sql", "0002_oauth_grants_1.postgres.sql", "0002_oauth_grants_1.sqlite.sql",
		"0003_oauth_tokens_1.postgres.sql", "0003_oauth_tokens_1.sqlite.sql", "0004_oauth_registrations_1.postgres.sql", "0004_oauth_registrations_1.sqlite.sql"}
	if !slices.Equal(names, want) {
		t.Fatalf("files %v", names)
	}

	for _, cmd := range []string{"issuer-table", "connector-table"} {
		if err := command(t, "", "oauth", cmd, "--dir", s.dir); err != nil {
			t.Fatalf("second %s = %v", cmd, err)
		}

		if again, _ := os.ReadDir(s.dir); len(again) != 8 {
			t.Fatalf("second %s wrote: %v", cmd, again)
		}

		if err := command(t, "", "oauth", cmd, "--dir", filepath.Join(s.dir, "none")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s into no folder = %v", cmd, err)
		}
	}
}

// testTableClash checks issuer-table refuses a database with either table
// of the app's own, and writes for the Issuer's own tables or none.
func (s *suite) testTableClash(t T) {
	for _, tc := range []struct {
		cmd    string
		create func(d *db.DB) error
	}{
		{"issuer-table", func(d *db.DB) error {
			_, err := db.Exec(t.Context(), d, `CREATE TABLE oauth_clients (id INTEGER PRIMARY KEY, label TEXT NOT NULL)`)
			return err
		}},
		{"issuer-table", func(d *db.DB) error {
			_, err := db.Exec(t.Context(), d, `CREATE TABLE oauth_grants (id INTEGER PRIMARY KEY, label TEXT NOT NULL)`)
			return err
		}},
		{"connector-table", func(d *db.DB) error {
			_, err := db.Exec(t.Context(), d, `CREATE TABLE oauth_tokens (id INTEGER PRIMARY KEY, label TEXT NOT NULL)`)
			return err
		}},
		{"connector-table", func(d *db.DB) error {
			_, err := db.Exec(t.Context(), d, `CREATE TABLE oauth_registrations (id INTEGER PRIMARY KEY, label TEXT NOT NULL)`)
			return err
		}},
	} {
		url := s.open(t)
		if err := tc.create(s.openDB(t, url)); err != nil {
			t.Fatal(err)
		}

		dir := t.TempDir()
		if err := command(t, url, "oauth", tc.cmd, "--dir", dir); err == nil || !strings.HasPrefix(err.Error(), "oauth "+tc.cmd+": this database already has") {
			t.Fatalf("%s on the app's table = %v", tc.cmd, err)
		}

		if files, _ := os.ReadDir(dir); len(files) != 0 {
			t.Fatalf("%s wrote %d files", tc.cmd, len(files))
		}
	}

	// oauth's own tables, and none: written.
	migrated := s.open(t)
	if _, err := db.Migrate(t.Context(), s.openDB(t, migrated), os.DirFS(s.dir)); err != nil {
		t.Fatal(err)
	}

	for _, url := range []string{migrated, s.open(t)} {
		for _, cmd := range []string{"issuer-table", "connector-table"} {
			if err := command(t, url, "oauth", cmd, "--dir", t.TempDir()); err != nil {
				t.Fatalf("%s = %v", cmd, err)
			}
		}
	}
}

// testFlow checks a full flow with a registered public client: consent,
// code, tokens, the Resource checking them in process with the grant in
// Via, Live, and revocation.
func (s *suite) testFlow(t T) {
	var created testkit.Got[oauth.GrantCreated]
	var revokedEv testkit.Got[oauth.GrantRevoked]
	stop := testkit.Events(t, created.Listener(), revokedEv.Listener())
	e := s.setup(t, nil)
	e.client(t, "cli", false)

	// The consent page names a registered client with no host.
	c := e.authorize(t, "cli")
	if c.ClientHost != "" || c.Client.Name != "Client cli" || c.RedirectHost != "client.test" || c.LocalOnly || !slices.Equal(c.Scopes, []string{"apps:read", "apps:write"}) {
		t.Fatalf("consent %+v", c)
	}

	// Approve, redeem, call the resource.
	tk := e.redeem(t, "cli", e.code(t, "cli", "apps:read"))
	if tk.Scope != "apps:read" || tk.ExpiresIn != 900 {
		t.Fatalf("tokens %+v", tk)
	}

	g := e.grantOf(t)
	webtest.New(t, e.router).Bearer(tk.Access).Get("/mcp").Status(http.StatusOK)
	want := auth.Caller{Kind: auth.KindAgent, ID: "cli", For: "u1", Via: "oauth:" + g.ID}
	if e.last.user != "u1" || e.last.caller != want || e.last.access.Grant != g.ID || !slices.Equal(e.last.access.Scopes, []string{"apps:read"}) || e.docs.total() != 0 {
		t.Fatalf("seen %+v after %d fetches", e.last, e.docs.total())
	}

	if g.ClientID != "cli" || g.ClientName != "Client cli" || g.Resource != mcpURL || !slices.Equal(g.Scopes, []string{"apps:read"}) || g.Created.IsZero() || g.Used.Before(g.Created) {
		t.Fatalf("grant %+v", g)
	}

	// Live until revoked; then the access token still works to its expiry
	// (ruling 3), and the refresh token stops.
	ctx := t.Context()
	if live, err := e.svc.Issuer.Live(ctx, g.ID); !live || err != nil {
		t.Fatalf("Live = %v, %v", live, err)
	}

	if err := e.svc.Issuer.Revoke(ctx, "u2", g.ID); err == nil {
		t.Fatal("Revoke of another user's grant")
	}

	if err := e.svc.Issuer.Revoke(ctx, "u1", g.ID); err != nil {
		t.Fatal(err)
	}

	if live, err := e.svc.Issuer.Live(ctx, g.ID); live || err != nil {
		t.Fatalf("Live after Revoke = %v, %v", live, err)
	}

	webtest.New(t, e.router).Bearer(tk.Access).Get("/mcp").Status(http.StatusOK)
	status, got := e.refresh(t, "cli", tk.Refresh, nil)
	wantError(t, "refresh after Revoke", status, got, http.StatusBadRequest, "invalid_grant")

	stop()
	if c := created.List(); len(c) != 1 || c[0].User != "u1" || c[0].ClientID != "cli" || c[0].Resource != mcpURL || !slices.Equal(c[0].Scopes, []string{"apps:read"}) || c[0].By != "user:u1" {
		t.Fatalf("created %+v", c)
	}

	if r := revokedEv.List(); len(r) != 1 || r[0] != (oauth.GrantRevoked{User: "u1", GrantID: g.ID, Reason: "user"}) {
		t.Fatalf("revoked %+v", r)
	}
}

// testCodes checks code redemption: client authentication, each check,
// expiry, and that a code used again revokes its grant.
func (s *suite) testCodes(t T) {
	var revokedEv testkit.Got[oauth.GrantRevoked]
	stop := testkit.Events(t, revokedEv.Listener())
	e := s.setup(t, nil)
	secret := e.client(t, "conf", true)
	e.client(t, "pub", false)
	code := e.code(t, "conf", "apps:read apps:write")
	form := func(edit func(url.Values)) url.Values {
		v := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {appCB}, "code_verifier": {verifier}}
		if edit != nil {
			edit(v)
		}

		return v
	}

	// Client authentication.
	for _, tc := range []struct {
		what       string
		form       url.Values
		id, secret string
	}{
		{"wrong secret", form(nil), "conf", "wrong"},
		{"no secret", form(func(v url.Values) { v.Set("client_id", "conf") }), "", ""},
		{"a public client with a secret", form(func(v url.Values) { v.Set("client_id", "pub"); v.Set("client_secret", "x") }), "", ""},
		{"an unknown client", form(func(v url.Values) { v.Set("client_id", "nobody") }), "", ""},
	} {
		status, tk := e.token(t, tc.form, tc.id, tc.secret)
		wantError(t, tc.what, status, tk, http.StatusUnauthorized, "invalid_client")
	}

	// Each check of the code; pub sends its ID in the form, conf Basic.
	for _, tc := range []struct {
		what, code string
		edit       func(url.Values)
	}{
		{"another client", "invalid_grant", func(v url.Values) { v.Set("client_id", "pub") }},
		{"another redirect", "invalid_grant", func(v url.Values) { v.Set("redirect_uri", appCB+"/x") }},
		{"a wrong verifier", "invalid_grant", func(v url.Values) { v.Set("code_verifier", strings.Repeat("w", 43)) }},
		{"an unknown code", "invalid_grant", func(v url.Values) { v.Set("code", "nope") }},
		{"another resource", "invalid_target", func(v url.Values) { v.Set("resource", "https://other.test") }},
	} {
		f := form(tc.edit)
		id, sec := "conf", secret
		if f.Has("client_id") {
			id, sec = "", ""
		}

		status, tk := e.token(t, f, id, sec)
		wantError(t, tc.what, status, tk, http.StatusBadRequest, tc.code)
	}

	// The secret in the form works too, with the resource named.
	status, tk := e.token(t, form(func(v url.Values) {
		v.Set("client_id", "conf")
		v.Set("client_secret", secret)
		v.Set("resource", mcpURL)
	}), "", "")
	if status != http.StatusOK || tk.Scope != "apps:read apps:write" {
		t.Fatalf("redeem = %d %+v", status, tk)
	}

	// Used again: refused, and the grant is revoked.
	g := e.grantOf(t)
	status, tk = e.token(t, form(nil), "conf", secret)
	wantError(t, "a code used again", status, tk, http.StatusBadRequest, "invalid_grant")
	if grants, _ := e.svc.Issuer.Grants(t.Context(), "u1"); len(grants) != 0 {
		t.Fatalf("grants after reuse %+v", grants)
	}

	// An expired code.
	code = e.code(t, "conf", "apps:read")
	if _, err := db.Exec(t.Context(), e.d, `UPDATE oauth_grants SET code_expires_at = $1`, time.Now().Add(-time.Second).UTC()); err != nil {
		t.Fatal(err)
	}

	status, tk = e.token(t, form(nil), "conf", secret)
	wantError(t, "an expired code", status, tk, http.StatusBadRequest, "invalid_grant")

	stop()
	if r := revokedEv.List(); len(r) != 1 || r[0] != (oauth.GrantRevoked{User: "u1", GrantID: g.ID, Reason: "code-reuse"}) {
		t.Fatalf("revoked %+v", r)
	}
}

// testRefresh checks rotation, scope and resource checks, the grace for a
// lost answer, reuse of an older token, a forged token, and expiry.
func (s *suite) testRefresh(t T) {
	var revokedEv testkit.Got[oauth.GrantRevoked]
	stop := testkit.Events(t, revokedEv.Listener())
	e := s.setup(t, nil)
	e.client(t, "cli", false)
	e.client(t, "other", false)
	t0 := e.redeem(t, "cli", e.code(t, "cli", "apps:read apps:write"))

	// Refusals that leave the grant as it is: another client, a scope not
	// granted, another resource, a token this app did not seal, and one
	// whose seal is broken.
	forged := t0.Refresh[:len(t0.Refresh)-1] + map[bool]string{true: "A", false: "B"}[!strings.HasSuffix(t0.Refresh, "A")]
	for _, tc := range []struct {
		what, client, code string
		more               url.Values
	}{
		{"another client", "other", "invalid_grant", nil},
		{"a scope not granted", "cli", "invalid_scope", url.Values{"scope": {"admin"}}},
		{"another resource", "cli", "invalid_target", url.Values{"resource": {"https://other.test"}}},
		{"an unknown token", "cli", "invalid_grant", url.Values{"refresh_token": {"nope"}}},
		{"a forged token", "cli", "invalid_grant", url.Values{"refresh_token": {forged}}},
	} {
		status, tk := e.refresh(t, tc.client, t0.Refresh, tc.more)
		wantError(t, tc.what, status, tk, http.StatusBadRequest, tc.code)
	}

	// Rotate, narrowing the scope of this access token.
	status, t1 := e.refresh(t, "cli", t0.Refresh, url.Values{"scope": {"apps:read"}, "resource": {mcpURL}})
	if status != http.StatusOK || t1.Scope != "apps:read" || t1.Refresh == t0.Refresh {
		t.Fatalf("refresh = %d %+v", status, t1)
	}

	// The answer was lost: the old token rotates once inside the grace.
	status, t2 := e.refresh(t, "cli", t0.Refresh, nil)
	if status != http.StatusOK || t2.Scope != "apps:read apps:write" {
		t.Fatalf("refresh in the grace = %d %+v", status, t2)
	}

	// The first token again, two rotations old: a reuse, which revokes
	// the grant, so the current token stops too.
	g := e.grantOf(t)
	status, tk := e.refresh(t, "cli", t0.Refresh, nil)
	wantError(t, "a token two rotations old", status, tk, http.StatusBadRequest, "invalid_grant")
	status, tk = e.refresh(t, "cli", t2.Refresh, nil)
	wantError(t, "the token after reuse", status, tk, http.StatusBadRequest, "invalid_grant")

	// The replaced token past the grace: a reuse too.
	t3 := e.redeem(t, "cli", e.code(t, "cli", "apps:read"))
	if status, _ := e.refresh(t, "cli", t3.Refresh, nil); status != http.StatusOK {
		t.Fatalf("refresh = %d", status)
	}

	g2 := e.grantOf(t)
	if _, err := db.Exec(t.Context(), e.d, `UPDATE oauth_grants SET refresh_replaced_at = $1`, time.Now().Add(-time.Minute).UTC()); err != nil {
		t.Fatal(err)
	}

	status, tk = e.refresh(t, "cli", t3.Refresh, nil)
	wantError(t, "reuse past the grace", status, tk, http.StatusBadRequest, "invalid_grant")

	// An expired refresh token.
	t4 := e.redeem(t, "cli", e.code(t, "cli", "apps:read"))
	if _, err := db.Exec(t.Context(), e.d, `UPDATE oauth_grants SET refresh_expires_at = $1`, time.Now().Add(-time.Second).UTC()); err != nil {
		t.Fatal(err)
	}

	status, tk = e.refresh(t, "cli", t4.Refresh, nil)
	wantError(t, "an expired token", status, tk, http.StatusBadRequest, "invalid_grant")

	stop()
	want := []oauth.GrantRevoked{{User: "u1", GrantID: g.ID, Reason: "refresh-reuse"}, {User: "u1", GrantID: g2.ID, Reason: "refresh-reuse"}}
	if r := revokedEv.List(); !slices.Equal(r, want) {
		t.Fatalf("revoked %+v", r)
	}
}

// testNoGrace checks a grace of 0 revokes on the first reuse.
func (s *suite) testNoGrace(t T) {
	e := s.setup(t, map[string]any{"OAuthIssuerRefreshGrace": time.Duration(0)})
	e.client(t, "cli", false)
	t0 := e.redeem(t, "cli", e.code(t, "cli", "apps:read"))
	if status, _ := e.refresh(t, "cli", t0.Refresh, nil); status != http.StatusOK {
		t.Fatalf("refresh = %d", status)
	}

	status, tk := e.refresh(t, "cli", t0.Refresh, nil)
	wantError(t, "reuse with no grace", status, tk, http.StatusBadRequest, "invalid_grant")
	if grants, _ := e.svc.Issuer.Grants(t.Context(), "u1"); len(grants) != 0 {
		t.Fatalf("grants %+v", grants)
	}
}

// testRevokeEndpoint checks RFC 7009 revocation: the client's refresh
// token revokes the grant; another client's, an access token or junk is
// answered 200 and changes nothing.
func (s *suite) testRevokeEndpoint(t T) {
	e := s.setup(t, nil)
	secret := e.client(t, "cli", true)
	e.client(t, "other", false)
	status, tk := e.token(t, url.Values{"grant_type": {"authorization_code"}, "code": {e.code(t, "cli", "apps:read")}, "redirect_uri": {appCB}, "code_verifier": {verifier}}, "cli", secret)
	if status != http.StatusOK {
		t.Fatalf("redeem = %d", status)
	}

	for _, tc := range []struct{ token, id, secret string }{{tk.Refresh, "other", ""}, {tk.Access, "cli", secret}, {"junk", "cli", secret}} {
		form := url.Values{"token": {tc.token}}
		if tc.secret == "" {
			form.Set("client_id", tc.id)
			post(webtest.New(t, e.router), "/oauth/revoke", form, "", "").Status(http.StatusOK)
		} else {
			post(webtest.New(t, e.router), "/oauth/revoke", form, tc.id, tc.secret).Status(http.StatusOK)
		}
	}

	// The client's own tokens revoke its grant whatever their age: two
	// rotations old is refresh-reuse; the replaced one inside the grace and
	// the current one are user; a grant gone already gets no event.
	var revokedEv testkit.Got[oauth.GrantRevoked]
	stop := testkit.Events(t, revokedEv.Listener())
	refreshAs := func(rt string) tokens {
		status, next := e.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}}, "cli", secret)
		if status != http.StatusOK {
			t.Fatalf("refresh = %d", status)
		}

		return next
	}
	newGrant := func() (tokens, oauth.Grant) {
		status, got := e.token(t, url.Values{"grant_type": {"authorization_code"}, "code": {e.code(t, "cli", "apps:read")}, "redirect_uri": {appCB}, "code_verifier": {verifier}}, "cli", secret)
		if status != http.StatusOK {
			t.Fatalf("redeem = %d", status)
		}

		return got, e.grantOf(t)
	}
	revoke := func(rt string) {
		post(webtest.New(t, e.router), "/oauth/revoke", url.Values{"token": {rt}}, "cli", secret).Status(http.StatusOK).HeaderIs("Cache-Control", "no-store")
		if grants, _ := e.svc.Issuer.Grants(t.Context(), "u1"); len(grants) != 0 {
			t.Fatalf("grants %+v", grants)
		}
	}

	g0 := e.grantOf(t)
	t1 := refreshAs(tk.Refresh)
	refreshAs(t1.Refresh)
	revoke(tk.Refresh)
	tk, g1 := newGrant()
	refreshAs(tk.Refresh)
	revoke(tk.Refresh)
	tk, g2 := newGrant()
	revoke(tk.Refresh)
	revoke(tk.Refresh)

	stop()
	want := []oauth.GrantRevoked{{User: "u1", GrantID: g0.ID, Reason: "refresh-reuse"}, {User: "u1", GrantID: g1.ID, Reason: "user"}, {User: "u1", GrantID: g2.ID, Reason: "user"}}
	if r := revokedEv.List(); !slices.Equal(r, want) {
		t.Fatalf("revoked %+v", r)
	}

	post(webtest.New(t, e.router), "/oauth/revoke", url.Values{"token": {"x"}}, "cli", "wrong").Status(http.StatusUnauthorized)
}

// testClients checks AddClient's IDs and secrets, a repeated ID, and
// RemoveClient revoking the client's grants.
func (s *suite) testClients(t T) {
	var revokedEv testkit.Got[oauth.GrantRevoked]
	stop := testkit.Events(t, revokedEv.Listener())
	e := s.setup(t, nil)
	ctx := t.Context()

	// A random ID, a secret for a confidential client only.
	c, secret, err := e.svc.Issuer.AddClient(ctx, e.d, oauth.ClientSpec{Name: "Gen", RedirectURIs: []string{appCB}, Confidential: true})
	if err != nil || c.ID == "" || secret == "" || !c.Confidential || c.Name != "Gen" || !slices.Equal(c.RedirectURIs, []string{appCB}) {
		t.Fatalf("AddClient = %+v, %q, %v", c, secret, err)
	}

	if _, _, err := e.svc.Issuer.AddClient(ctx, e.d, oauth.ClientSpec{ID: c.ID, Name: "Again", RedirectURIs: []string{appCB}}); !errors.Is(err, db.ErrUnique) {
		t.Fatalf("AddClient again = %v", err)
	}

	// A confidential client shows as one on the consent page.
	if got := e.authorize(t, c.ID); !got.Client.Confidential {
		t.Fatalf("consent %+v", got)
	}

	// Removing it revokes its grant; it is gone from the authorize endpoint.
	e.code(t, c.ID, "apps:read")
	g, _ := e.svc.Issuer.Grants(ctx, "u1")
	if err := e.svc.Issuer.RemoveClient(ctx, c.ID); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.Issuer.RemoveClient(ctx, c.ID); err == nil {
		t.Fatal("RemoveClient twice")
	}

	v := url.Values{"response_type": {"code"}, "client_id": {c.ID}, "redirect_uri": {appCB}, "code_challenge": {s256(verifier)}, "code_challenge_method": {"S256"}, "resource": {mcpURL}}
	e.user.Get("/oauth/authorize?" + v.Encode()).Status(http.StatusBadRequest)

	stop()
	if r := revokedEv.List(); len(g) != 0 || len(r) != 1 || r[0].Reason != "client-removed" || r[0].User != "u1" {
		t.Fatalf("revoked %+v, grants %+v", r, g)
	}
}

// testGrants checks Grants lists redeemed grants newest first, and
// RevokeAll ends them all.
func (s *suite) testGrants(t T) {
	var revokedEv testkit.Got[oauth.GrantRevoked]
	stop := testkit.Events(t, revokedEv.Listener())
	e := s.setup(t, nil)
	e.client(t, "cli", false)
	e.redeem(t, "cli", e.code(t, "cli", "apps:read"))
	time.Sleep(2 * time.Millisecond)
	e.redeem(t, "cli", e.code(t, "cli", "apps:write"))
	e.code(t, "cli", "apps:read")

	ctx := t.Context()
	grants, err := e.svc.Issuer.Grants(ctx, "u1")
	if err != nil || len(grants) != 2 || !slices.Equal(grants[0].Scopes, []string{"apps:write"}) {
		t.Fatalf("Grants = %+v, %v", grants, err)
	}

	if err := e.svc.Issuer.RevokeAll(ctx, "u1"); err != nil {
		t.Fatal(err)
	}

	if grants, _ := e.svc.Issuer.Grants(ctx, "u1"); len(grants) != 0 {
		t.Fatalf("Grants after RevokeAll = %+v", grants)
	}

	stop()
	if r := revokedEv.List(); len(r) != 3 {
		t.Fatalf("revoked %+v", r)
	}
}

// testRegister checks RFC 7591 registration of a public and a
// confidential client, each then running the flow.
func (s *suite) testRegister(t T) {
	e := s.setup(t, map[string]any{"OAuthIssuerRegistration": true})
	reg := func(body string) map[string]any {
		req := httptest.NewRequest(http.MethodPost, "https://example.test/oauth/register", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		var got map[string]any
		webtest.New(t, e.router).Do(req).Status(http.StatusCreated).HeaderIs("Cache-Control", "no-store").JSON(&got)
		return got
	}

	// A public client.
	pub := reg(`{"redirect_uris":["` + appCB + `"],"client_name":"CLI","token_endpoint_auth_method":"none"}`)
	if pub["client_secret"] != nil || pub["client_name"] != "CLI" {
		t.Fatalf("public %v", pub)
	}

	e.redeem(t, pub["client_id"].(string), e.code(t, pub["client_id"].(string), "apps:read"))

	// A confidential one, by default, with no name.
	conf := reg(`{"redirect_uris":["` + appCB + `"]}`)
	id, secret := conf["client_id"].(string), conf["client_secret"].(string)
	if conf["token_endpoint_auth_method"] != "client_secret_basic" || conf["client_name"] != "unnamed client" {
		t.Fatalf("confidential %v", conf)
	}

	status, _ := e.token(t, url.Values{"grant_type": {"authorization_code"}, "code": {e.code(t, id, "apps:read")}, "redirect_uri": {appCB}, "code_verifier": {verifier}}, id, secret)
	if status != http.StatusOK {
		t.Fatalf("redeem = %d", status)
	}
}

// testPrune checks the first write prunes dead grants and keeps live
// ones, and a failed prune is a warning line.
func (s *suite) testPrune(t T) {
	e := s.setup(t, nil)
	e.client(t, "cli", false)
	past, future := time.Now().Add(-time.Hour).UTC(), time.Now().Add(time.Hour).UTC()
	for _, r := range []struct {
		id                       string
		codeExpires, refreshTill *time.Time
		refresh                  []byte
	}{
		{"old-code", &past, nil, nil},
		{"old-refresh", nil, &past, []byte("r1")},
		{"live", nil, &future, []byte("r2")},
		{"pending", &future, nil, nil},
	} {
		if _, err := db.Exec(t.Context(), e.d, `INSERT INTO oauth_grants (id, user_id, client_id, resource, scopes, code_expires_at, redirect_uri, refresh_hash, refresh_expires_at) VALUES ($1, 'u9', 'cli', $2, '[]', $3, $4, $5, $6)`,
			r.id, mcpURL, r.codeExpires, appCB, r.refresh, r.refreshTill); err != nil {
			t.Fatal(err)
		}
	}

	e.code(t, "cli", "apps:read")
	ids, err := db.Query[string](t.Context(), e.d, `SELECT id FROM oauth_grants WHERE user_id = 'u9' ORDER BY id`)
	if err != nil || !slices.Equal(ids, []string{"live", "pending"}) {
		t.Fatalf("left %v, %v", ids, err)
	}

	// A failed prune.
	var g guard
	testkit.Events(t, g.listener())
	f := s.setup(t, nil)
	f.client(t, "cli", false)
	g.set("DELETE FROM oauth_grants WHERE id IN")
	f.code(t, "cli", "apps:read")
	if !strings.Contains(f.logs.String(), "oauth: prune failed") {
		t.Fatalf("logs %s", f.logs.String())
	}
}

// guard refuses SQL statements by prefix, or those fn picks.
type guard struct {
	mu       sync.Mutex
	prefixes []string
	fn       func(sql string) bool
}

// setFunc refuses the statements fn picks; nil refuses none.
func (g *guard) setFunc(fn func(sql string) bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.fn = fn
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

		if g.fn != nil && g.fn(st.SQL) {
			return errors.New("guard: refused")
		}

		return nil
	})
}

// testDBError checks each database error fails its request with 500 or
// its method with an error, never a refusal that looks like a client's.
func (s *suite) testDBError(t T) {
	var g guard
	testkit.Events(t, g.listener())
	e := s.setup(t, map[string]any{"OAuthIssuerRegistration": true})
	secret := e.client(t, "cli", true)
	ctx := t.Context()
	anon := webtest.New(t, e.router)
	codeForm := func(code string) url.Values {
		return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {appCB}, "code_verifier": {verifier}}
	}

	// The endpoints.
	code := e.code(t, "cli", "apps:read")
	registerOne := func() *webtest.Response {
		req := httptest.NewRequest(http.MethodPost, "https://example.test/oauth/register", strings.NewReader(`{"redirect_uris":["`+appCB+`"]}`))
		req.Header.Set("Content-Type", "application/json")
		return anon.Do(req)
	}
	for _, tc := range []struct {
		what   string
		prefix string
		send   func() *webtest.Response
	}{
		{"authorize", "SELECT id, name, uri", func() *webtest.Response {
			v := url.Values{"response_type": {"code"}, "client_id": {"cli"}, "redirect_uri": {appCB}, "code_challenge": {s256(verifier)}, "code_challenge_method": {"S256"}, "resource": {mcpURL}}
			return e.user.Get("/oauth/authorize?" + v.Encode())
		}},
		{"token client", "SELECT id, name, uri", func() *webtest.Response { return post(anon, "/oauth/token", codeForm(code), "cli", secret) }},
		{"redeem find", "SELECT id, user_id", func() *webtest.Response { return post(anon, "/oauth/token", codeForm(code), "cli", secret) }},
		{"redeem claim", "UPDATE oauth_grants SET code_expires_at", func() *webtest.Response { return post(anon, "/oauth/token", codeForm(code), "cli", secret) }},
		{"revoke client", "SELECT id, name, uri", func() *webtest.Response {
			return post(anon, "/oauth/revoke", url.Values{"token": {"x"}}, "cli", secret)
		}},
		{"register", "INSERT INTO oauth_clients", registerOne},
		{"register prune", "DELETE FROM oauth_clients WHERE origin", registerOne},
		{"register count", "SELECT COUNT(*)", registerOne},
	} {
		g.set(tc.prefix)
		if r := tc.send(); r.Code != http.StatusInternalServerError {
			t.Errorf("%s = %d %s", tc.what, r.Code, r.Body)
		}

		g.set()
	}

	// Approve's write.
	c := e.authorize(t, "cli")
	g.set("INSERT INTO oauth_grants")
	post(e.user, "/approve", url.Values{oauth.FormField: {c.Form}, "grant": {"apps:read"}}, "", "").Status(http.StatusInternalServerError)
	g.set()

	// The writes after a good find: refresh rotation, code reuse, revoke.
	status, tk := e.token(t, codeForm(code), "cli", secret)
	if status != http.StatusOK {
		t.Fatalf("redeem = %d", status)
	}

	for _, tc := range []struct {
		what, prefix string
		send         func() *webtest.Response
	}{
		{"refresh find", "SELECT id, user_id", func() *webtest.Response {
			return post(anon, "/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.Refresh}}, "cli", secret)
		}},
		{"revoke find", "SELECT id, user_id", func() *webtest.Response {
			return post(anon, "/oauth/revoke", url.Values{"token": {tk.Refresh}}, "cli", secret)
		}},
		{"refresh rotate", "UPDATE oauth_grants SET refresh_prev_hash", func() *webtest.Response {
			return post(anon, "/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.Refresh}}, "cli", secret)
		}},
		{"code reuse revoke", "DELETE FROM oauth_grants WHERE id =", func() *webtest.Response { return post(anon, "/oauth/token", codeForm(code), "cli", secret) }},
		{"revoke delete", "DELETE FROM oauth_grants WHERE id =", func() *webtest.Response {
			return post(anon, "/oauth/revoke", url.Values{"token": {tk.Refresh}}, "cli", secret)
		}},
	} {
		g.set(tc.prefix)
		if r := tc.send(); r.Code != http.StatusInternalServerError {
			t.Errorf("%s = %d %s", tc.what, r.Code, r.Body)
		}

		g.set()
	}

	// The methods.
	gr := e.grantOf(t)
	for _, tc := range []struct {
		what, prefix string
		run          func() error
	}{
		{"Grants", "SELECT id, user_id", func() error { _, err := e.svc.Issuer.Grants(ctx, "u1"); return err }},
		{"Revoke", "DELETE FROM oauth_grants WHERE id", func() error { return e.svc.Issuer.Revoke(ctx, "u1", gr.ID) }},
		{"RevokeAll delete", "DELETE FROM oauth_grants WHERE user_id", func() error { return e.svc.Issuer.RevokeAll(ctx, "u1") }},
		{"Live", "SELECT id FROM oauth_grants WHERE id", func() error { _, err := e.svc.Issuer.Live(ctx, gr.ID); return err }},
		{"RemoveClient grants", "DELETE FROM oauth_grants WHERE client_id", func() error { return e.svc.Issuer.RemoveClient(ctx, "cli") }},
		{"RemoveClient client", "DELETE FROM oauth_clients", func() error { return e.svc.Issuer.RemoveClient(ctx, "cli") }},
		{"RemoveClient mark", "INSERT INTO oauth_clients (id, name, redirect_uris, origin", func() error { return e.svc.Issuer.RemoveClient(ctx, "https://client.test/c.json") }},
		{"AddClient mark", "DELETE FROM oauth_clients WHERE id = $1 AND origin", func() error {
			_, _, err := e.svc.Issuer.AddClient(ctx, e.d, oauth.ClientSpec{Name: "n", RedirectURIs: []string{appCB}})
			return err
		}},
		{"AddClient", "INSERT INTO oauth_clients", func() error {
			_, _, err := e.svc.Issuer.AddClient(ctx, e.d, oauth.ClientSpec{Name: "n", RedirectURIs: []string{appCB}})
			return err
		}},
	} {
		g.set(tc.prefix)
		if err := tc.run(); err == nil || !strings.Contains(err.Error(), "guard: refused") {
			t.Errorf("%s = %v", tc.what, err)
		}

		g.set()
	}
}

// testRace checks the compare-and-set claims: a code another request
// claimed first revokes the grant, and a refresh token another request
// rotated first is refused.
func (s *suite) testRace(t T) {
	e := s.setup(t, nil)
	e.client(t, "cli", false)

	var revokedEv testkit.Got[oauth.GrantRevoked]
	stop := testkit.Events(t, revokedEv.Listener())

	// A listener that runs a statement first, as a request that came just
	// before would.
	type first struct {
		prefix string
		run    func(ctx context.Context) error
	}
	var before atomic.Pointer[first]
	testkit.Events(t, event.Before(func(ctx context.Context, st db.Statement) error {
		f := before.Load()
		if f == nil || !strings.HasPrefix(st.SQL, f.prefix) {
			return nil
		}

		before.Store(nil)

		return f.run(ctx)
	}))
	redeemForm := func(code string) url.Values {
		return url.Values{"grant_type": {"authorization_code"}, "client_id": {"cli"}, "code": {code}, "redirect_uri": {appCB}, "code_verifier": {verifier}}
	}

	// The code is claimed first: the grant is revoked as a reuse.
	code := e.code(t, "cli", "apps:read")
	ids, err := db.Query[string](t.Context(), e.d, `SELECT id FROM oauth_grants`)
	if err != nil || len(ids) != 1 {
		t.Fatalf("grants %v, %v", ids, err)
	}

	g := oauth.Grant{ID: ids[0]}
	before.Store(&first{"UPDATE oauth_grants SET code_expires_at = NULL", func(ctx context.Context) error {
		_, err := db.Exec(ctx, e.d, `UPDATE oauth_grants SET code_expires_at = NULL`)
		return err
	}})
	status, tk := e.token(t, redeemForm(code), "", "")
	wantError(t, "a code claimed first", status, tk, http.StatusBadRequest, "invalid_grant")

	// The user revokes the grant between the find and the claim: refused,
	// and no reuse event, as nothing was reused.
	code = e.code(t, "cli", "apps:read")
	before.Store(&first{"UPDATE oauth_grants SET code_expires_at = NULL", func(ctx context.Context) error {
		_, err := db.Exec(ctx, e.d, `DELETE FROM oauth_grants`)
		return err
	}})
	status, tk = e.token(t, redeemForm(code), "", "")
	wantError(t, "a code of a grant revoked meanwhile", status, tk, http.StatusBadRequest, "invalid_grant")

	// Two refreshes with one token: the one that loses the race reads the
	// row again and gets the grace rotation.
	t0 := e.redeem(t, "cli", e.code(t, "cli", "apps:read"))
	before.Store(&first{"UPDATE oauth_grants SET refresh_prev_hash = refresh_hash", func(ctx context.Context) error {
		_, err := db.Exec(ctx, e.d, `UPDATE oauth_grants SET refresh_prev_hash = refresh_hash, refresh_hash = $1, refresh_replaced_at = $2`, []byte("winner"), time.Now().UTC())
		return err
	}})
	if status, tk = e.refresh(t, "cli", t0.Refresh, nil); status != http.StatusOK {
		t.Fatalf("the refresh that lost = %d %+v", status, tk)
	}

	// The row is gone when read again: refused.
	t1 := e.redeem(t, "cli", e.code(t, "cli", "apps:read"))
	before.Store(&first{"UPDATE oauth_grants SET refresh_prev_hash = refresh_hash", func(ctx context.Context) error {
		_, err := db.Exec(ctx, e.d, `DELETE FROM oauth_grants`)
		return err
	}})
	status, tk = e.refresh(t, "cli", t1.Refresh, nil)
	wantError(t, "a refresh of a grant revoked meanwhile", status, tk, http.StatusBadRequest, "invalid_grant")

	stop()
	if r := revokedEv.List(); len(r) != 1 || r[0] != (oauth.GrantRevoked{User: "u1", GrantID: g.ID, Reason: "code-reuse"}) {
		t.Fatalf("revoked %+v", r)
	}
}

// testErrors checks where an authorize error after the redirect URI goes:
// back to a client the app added, with its query kept, and a page for a
// client from /oauth/register.
func (s *suite) testErrors(t T) {
	e := s.setup(t, map[string]any{"OAuthIssuerRegistration": true})
	if _, _, err := e.svc.Issuer.AddClient(t.Context(), e.d, oauth.ClientSpec{ID: "app", Name: "App", RedirectURIs: []string{appCB + "?x=1"}}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "https://example.test/oauth/register", strings.NewReader(`{"redirect_uris":["`+appCB+`"],"token_endpoint_auth_method":"none"}`))
	req.Header.Set("Content-Type", "application/json")
	var reg map[string]any
	webtest.New(t, e.router).Do(req).Status(http.StatusCreated).JSON(&reg)

	// The two origins are kept apart on the row.
	origins, err := db.Query[string](t.Context(), e.d, `SELECT origin FROM oauth_clients ORDER BY origin`)
	if err != nil || !slices.Equal(origins, []string{"app", "register"}) {
		t.Fatalf("origins %v, %v", origins, err)
	}

	// The app's client: back to it, its query kept, with iss and state.
	v := url.Values{"response_type": {"code"}, "client_id": {"app"}, "redirect_uri": {appCB + "?x=1"}, "code_challenge": {s256(verifier)}, "code_challenge_method": {"S256"}, "resource": {"https://other.test"}, "state": {"st1"}}
	loc, _ := url.Parse(e.user.Get("/oauth/authorize?" + v.Encode()).Status(http.StatusFound).Header.Get("Location"))
	if q := loc.Query(); q.Get("x") != "1" || q.Get("error") != "invalid_target" || q.Get("state") != "st1" || q.Get("iss") != iss {
		t.Fatalf("Location %v", loc)
	}

	// A registered client: a page naming the error.
	v.Set("client_id", reg["client_id"].(string))
	v.Set("redirect_uri", appCB)
	v.Set("resource", mcpURL)
	v.Set("scope", "admin")
	if r := e.user.Get("/oauth/authorize?" + v.Encode()).Status(http.StatusBadRequest); r.Header.Get("Location") != "" || strings.TrimSpace(r.Body) != "oauth: invalid_scope" {
		t.Fatalf("answer %q", r.Body)
	}
}

// testRemoveDocument checks RemoveClient of a metadata document client:
// its grants go, its document is not taken again, its leftover codes and
// tokens are refused, and AddClient of that ID replaces the mark.
func (s *suite) testRemoveDocument(t T) {
	var revokedEv testkit.Got[oauth.GrantRevoked]
	var refused testkit.Got[oauth.ClientRefused]
	stop := testkit.Events(t, revokedEv.Listener(), refused.Listener())
	e := s.setup(t, nil)
	doc := "https://client.test/oauth/client.json"
	e.docs.doc(doc, appCB)
	ctx := t.Context()

	// A grant of the document client, and a code not yet redeemed.
	tk := e.redeem(t, doc, e.code(t, doc, "apps:read"))
	g := e.grantOf(t)
	code := e.code(t, doc, "apps:read")
	if err := e.svc.Issuer.RemoveClient(ctx, doc); err != nil {
		t.Fatalf("RemoveClient = %v", err)
	}

	if grants, _ := e.svc.Issuer.Grants(ctx, "u1"); len(grants) != 0 {
		t.Fatalf("grants %+v", grants)
	}

	// The document is refused without a fetch; the code and the token too.
	before := e.docs.count(doc)
	e.user.Get(authPath(doc, nil)).Status(http.StatusBadRequest)
	if e.docs.count(doc) != before {
		t.Fatal("fetched a removed client's document")
	}

	status, got := e.token(t, url.Values{"grant_type": {"authorization_code"}, "client_id": {doc}, "code": {code}, "redirect_uri": {appCB}, "code_verifier": {verifier}}, "", "")
	wantError(t, "a removed client's code", status, got, http.StatusUnauthorized, "invalid_client")
	status, got = e.refresh(t, doc, tk.Refresh, nil)
	wantError(t, "a removed client's token", status, got, http.StatusUnauthorized, "invalid_client")

	// Removing it again keeps the mark.
	if err := e.svc.Issuer.RemoveClient(ctx, doc); err != nil {
		t.Fatalf("RemoveClient again = %v", err)
	}

	// AddClient of that ID replaces the mark: an app client, no fetch.
	if _, _, err := e.svc.Issuer.AddClient(ctx, e.d, oauth.ClientSpec{ID: doc, Name: "Pinned", RedirectURIs: []string{appCB}}); err != nil {
		t.Fatal(err)
	}

	if c := e.authorize(t, doc); c.Client.Name != "Pinned" || c.ClientHost != "" || e.docs.count(doc) != before {
		t.Fatalf("consent %+v", c)
	}

	stop()
	if r := revokedEv.List(); len(r) != 2 || r[0].Reason != "client-removed" || r[0].GrantID != g.ID && r[1].GrantID != g.ID {
		t.Fatalf("revoked %+v", r)
	}

	if r := refused.List(); len(r) != 1 || r[0] != (oauth.ClientRefused{ClientID: doc, Reason: "metadata"}) {
		t.Fatalf("refused %+v", r)
	}
}

// testDocuments checks a metadata document client: the consent page data,
// the cache, loopback ports, LocalOnly, error pages, a redirected document,
// and each refusal with its event.
func (s *suite) testDocuments(t T) {
	var refused testkit.Got[oauth.ClientRefused]
	stop := testkit.Events(t, refused.Listener())
	e := s.setup(t, nil)
	doc := "https://client.test/oauth/client.json"
	e.docs.doc(doc, appCB, "http://127.0.0.1:9000/cb")

	// The consent page gets the client, both hosts and the request.
	e.user.Get(authPath(doc, func(v url.Values) { v.Set("scope", "apps:read") })).Status(http.StatusOK).HeaderIs("X-Frame-Options", "DENY")
	c := e.consent
	if c.Client.Name != "Demo" || c.Client.URI != "https://client.test" || c.Client.Logo != "" || c.ClientHost != "client.test" || c.RedirectHost != "client.test" || c.LocalOnly || !slices.Equal(c.Scopes, []string{"apps:read"}) {
		t.Fatalf("consent %+v", c)
	}

	// Kept; no scope asks for all; a loopback redirect on any port.
	e.user.Get(authPath(doc, func(v url.Values) { v.Set("redirect_uri", "http://127.0.0.1:5555/cb") })).Status(http.StatusOK)
	if e.docs.count(doc) != 1 || !slices.Equal(e.consent.Scopes, []string{"apps:read", "apps:write"}) || e.consent.RedirectHost != "127.0.0.1:5555" {
		t.Fatalf("%d fetches, consent %+v", e.docs.count(doc), e.consent)
	}

	// Every redirect loopback: LocalOnly.
	local := "https://client.test/local.json"
	e.docs.doc(local, "http://localhost:1/cb")
	e.user.Get(authPath(local, func(v url.Values) { v.Set("redirect_uri", "http://localhost:2/cb") })).Status(http.StatusOK)
	if !e.consent.LocalOnly {
		t.Fatal("LocalOnly")
	}

	// A redirect not registered, and resource or scope errors: pages.
	e.user.Get(authPath(doc, func(v url.Values) { v.Set("redirect_uri", "https://evil.test/cb") })).Status(http.StatusBadRequest)
	for edit, want := range map[*func(url.Values)]string{
		new(func(v url.Values) { v.Set("resource", "https://other.test") }): "oauth: invalid_target",
		new(func(v url.Values) { v.Set("scope", "admin") }):                 "oauth: invalid_scope",
	} {
		if r := e.user.Get(authPath(doc, *edit)).Status(http.StatusBadRequest); r.Header.Get("Location") != "" || strings.TrimSpace(r.Body) != want {
			t.Fatalf("answer %q", r.Body)
		}
	}

	// A document served from another URL after a redirect: refused, not
	// kept.
	moved := "https://client.test/moved.json"
	e.docs.set(moved, "redirect:https://evil.test/doc.json")
	e.docs.set("https://evil.test/doc.json", `{"client_id":"`+moved+`","redirect_uris":["`+appCB+`"]}`)
	for range 2 {
		e.user.Get(authPath(moved, nil)).Status(http.StatusBadRequest)
	}

	if e.docs.count(moved) != 2 {
		t.Fatalf("%d fetches of the moved document", e.docs.count(moved))
	}

	// Documents refused, and URLs never fetched.
	e.docs.set("https://client.test/other.json", `{"client_id":"https://client.test/x","redirect_uris":["`+appCB+`"]}`)
	e.docs.set("https://client.test/secret.json", `{"client_id":"https://client.test/secret.json","token_endpoint_auth_method":"client_secret_basic","redirect_uris":["`+appCB+`"]}`)
	e.docs.set("https://client.test/big.json", strings.Repeat(" ", 16<<10+1))
	for _, id := range []string{"https://client.test/other.json", "https://client.test/secret.json", "https://client.test/none.json", "https://client.test/big.json",
		"https://10.0.0.1/c.json", "https://localhost/c.json", "https://a.localhost/c.json", "https://client.test", "https://client.test/", "https://client.test/c?x=1", "https://u@client.test/c", "https:client"} {
		e.user.Get(authPath(id, nil)).Status(http.StatusBadRequest)
	}

	for _, host := range []string{"10.0.0.1", "localhost", "a.localhost"} {
		if e.docs.count("https://"+host+"/c.json") != 0 {
			t.Errorf("fetched from %s", host)
		}
	}

	stop()
	reasons := map[string]int{}
	for _, r := range refused.List() {
		reasons[r.Reason]++
	}

	if reasons["redirect"] != 1 || reasons["metadata"] != 14 {
		t.Fatalf("refused %v", reasons)
	}
}

// testDocumentLimit checks a user makes at most 10 uncached document
// fetches a minute, and another user has their own.
func (s *suite) testDocumentLimit(t T) {
	e := s.setup(t, nil)
	for n := range 10 {
		e.user.Get(authPath("https://client.test/c"+strconv.Itoa(n), nil)).Status(http.StatusBadRequest)
	}

	e.user.Get(authPath("https://client.test/more", nil)).Status(http.StatusTooManyRequests)
	webtest.New(t, e.router).Bearer("u2-secret").Get(authPath("https://client.test/more", nil)).Status(http.StatusBadRequest)
}

// testAppPolicy checks the app's own Content-Security-Policy stays on the
// consent page and on an error page, beside frame-ancestors 'none'.
func (s *suite) testAppPolicy(t T) {
	e := s.setup(t, nil)
	doc := "https://client.test/oauth/client.json"
	e.docs.doc(doc, appCB)
	router := testkit.Router(t)
	router.Use(func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Content-Security-Policy", "default-src 'self'")
			return next(w, r)
		}
	})
	e.svc.Issuer.Mount(router, func(http.ResponseWriter, *http.Request) error { return nil }, auth.Middleware(signedIn{"u1-secret": "u1"}), auth.Required)
	c := webtest.New(t, router).Bearer("u1-secret")
	for path, status := range map[string]int{authPath(doc, nil): http.StatusOK, authPath(doc, func(v url.Values) { v.Set("redirect_uri", "https://evil.test") }): http.StatusBadRequest} {
		if csp := c.Get(path).Status(status).Header.Values("Content-Security-Policy"); len(csp) != 2 || csp[0] != "default-src 'self'" || csp[1] != "frame-ancestors 'none'" {
			t.Errorf("policies %q", csp)
		}
	}
}

// keyUser is a user-kind API key of u1 with restricted scopes.
type keyUser struct{}

// Challenge returns Bearer.
func (keyUser) Challenge() string { return "Bearer" }

// Authenticate returns u1 for the key.
func (k keyUser) Authenticate(r *http.Request) (string, error) {
	id, err := k.Identify(r)

	return id.User, err
}

// Identify returns u1, acting for themselves with a restricted key.
func (keyUser) Identify(r *http.Request) (auth.Identity, error) {
	if r.Header.Get("Authorization") != "Bearer shop_k_KEY" {
		return auth.Identity{}, auth.ErrNoUser
	}

	return auth.Identity{User: "u1", Caller: auth.Caller{Kind: auth.KindUser, ID: "u1", Via: "apikey:KEY"}, Scopes: []string{"apps:read"}}, nil
}

// testDelegated checks a user-kind API key with restricted scopes, and a
// shared bearer token, are refused at authorize, Approve and Deny, while
// the session sign-in passes.
func (s *suite) testDelegated(t T) {
	e := s.setup(t, nil)
	e.client(t, "cli", false)
	router := testkit.Router(t)
	who := auth.Middleware(auth.First(signedIn{"u1-secret": "u1"}, keyUser{}, token.New(config.NewSecret("shared-0123456789abcdef0123456789abcdef"), "u1")))
	e.svc.Issuer.Mount(router, func(w http.ResponseWriter, r *http.Request) error {
		e.consent, _ = oauth.ConsentOf(r)
		return nil
	}, who, auth.Required)
	router.Handle("POST /deny", e.svc.Issuer.Deny, who)
	router.Handle("POST /approve", func(w http.ResponseWriter, r *http.Request) error {
		return e.svc.Issuer.Approve(w, r, []string{"apps:write"})
	}, who)

	// The session user gets the form; the others cannot use it.
	user := webtest.New(t, router).Bearer("u1-secret")
	user.Get(authPath("cli", nil)).Status(http.StatusOK)
	form := url.Values{oauth.FormField: {e.consent.Form}}
	for _, secret := range []string{"shop_k_KEY", "shared-0123456789abcdef0123456789abcdef"} {
		other := user.Bearer(secret)
		other.Get(authPath("cli", nil)).Status(http.StatusForbidden)
		post(other, "/approve", form, "", "").Status(http.StatusForbidden)
		post(other, "/deny", form, "", "").Status(http.StatusForbidden)
	}

	if grants, _ := e.svc.Issuer.Grants(t.Context(), "u1"); len(grants) != 0 {
		t.Fatalf("grants %+v", grants)
	}

	post(user, "/approve", form, "", "").Status(http.StatusSeeOther)
}

// testTokenRules checks the token endpoint's client rules for document
// clients, that another client's redeemed code revokes nothing, and that
// a grant with no stored challenge is refused, not a crash.
func (s *suite) testTokenRules(t T) {
	var revokedEv testkit.Got[oauth.GrantRevoked]
	stop := testkit.Events(t, revokedEv.Listener())
	e := s.setup(t, nil)
	e.client(t, "cli", false)
	doc := "https://client.test/oauth/client.json"
	anon := webtest.New(t, e.router)

	// A document client with a secret; an unknown grant type.
	post(anon, "/oauth/token", url.Values{"grant_type": {"authorization_code"}}, doc, "s").Status(http.StatusUnauthorized)
	post(anon, "/oauth/revoke", url.Values{"client_id": {doc}, "client_secret": {"s"}}, "", "").Status(http.StatusUnauthorized)
	if r := post(anon, "/oauth/token", url.Values{"grant_type": {"password"}}, doc, "").Status(http.StatusBadRequest); !strings.Contains(r.Body, `"unsupported_grant_type"`) {
		t.Fatalf("body %s", r.Body)
	}

	// A redeemed code posted again by another client: refused, and the
	// grant stays.
	code := e.code(t, "cli", "apps:read")
	e.redeem(t, "cli", code)
	status, tk := e.token(t, url.Values{"grant_type": {"authorization_code"}, "client_id": {doc}, "code": {code}, "redirect_uri": {appCB}, "code_verifier": {verifier}}, "", "")
	wantError(t, "another client's code", status, tk, http.StatusBadRequest, "invalid_grant")
	e.grantOf(t)

	// A grant whose code has no challenge.
	if _, err := db.Exec(t.Context(), e.d, `INSERT INTO oauth_grants (id, user_id, client_id, resource, scopes, code_hash, code_expires_at, redirect_uri) VALUES ('nochallenge', 'u2', 'cli', $1, '[]', $2, $3, $4)`,
		mcpURL, sha(`code-x`), time.Now().Add(time.Minute).UTC(), appCB); err != nil {
		t.Fatal(err)
	}

	status, tk = e.token(t, url.Values{"grant_type": {"authorization_code"}, "client_id": {"cli"}, "code": {"code-x"}, "redirect_uri": {appCB}, "code_verifier": {verifier}}, "", "")
	wantError(t, "a code with no challenge", status, tk, http.StatusBadRequest, "invalid_grant")

	stop()
	if r := revokedEv.List(); len(r) != 0 {
		t.Fatalf("revoked %+v", r)
	}
}

// sha returns the SHA-256 of s.
func sha(s string) []byte {
	sum := sha256.Sum256([]byte(s))

	return sum[:]
}

// testRegistry checks registration at 1000 registered clients: those
// unused for 30 days are pruned, then the oldest unused one older than a
// consent and a code is evicted, and with none such the answer is 503.
func (s *suite) testRegistry(t T) {
	e := s.setup(t, map[string]any{"OAuthIssuerRegistration": true})
	ctx := t.Context()
	fresh, old := time.Now().UTC(), time.Now().Add(-31*24*time.Hour).UTC()
	if _, err := db.Exec(ctx, e.d, `INSERT INTO oauth_clients (id, name, redirect_uris, origin, created_at) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000) SELECT 'r' || i, 'r', '[]', 'register', $1 FROM n`, fresh); err != nil {
		t.Fatal(err)
	}

	register := func() *webtest.Response {
		req := httptest.NewRequest(http.MethodPost, "https://example.test/oauth/register", strings.NewReader(`{"redirect_uris":["`+appCB+`"],"token_endpoint_auth_method":"none"}`))
		req.Header.Set("Content-Type", "application/json")
		return webtest.New(t, e.router).Do(req)
	}

	// A failed eviction fails the registration.
	var g guard
	testkit.Events(t, g.listener())
	g.set("DELETE FROM oauth_clients WHERE id = (SELECT")
	register().Status(http.StatusInternalServerError)
	g.set()

	// Full of fresh clients with no grant, which a consent may still be
	// using: none is evicted, 503.
	register().Status(http.StatusServiceUnavailable)

	// One is older than a consent and a code: it is evicted, and the
	// registration succeeds.
	if _, err := db.Exec(ctx, e.d, `UPDATE oauth_clients SET created_at = $1 WHERE id = 'r7'`, fresh.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	register().Status(http.StatusCreated)
	if ids, err := db.Query[string](ctx, e.d, `SELECT id FROM oauth_clients WHERE id = 'r7'`); err != nil || len(ids) != 0 {
		t.Fatalf("r7 left %v, %v", ids, err)
	}

	// An old client with a grant is not pruned; one without is.
	if _, err := db.Exec(ctx, e.d, `UPDATE oauth_clients SET created_at = $1 WHERE id IN ('r1', 'r2')`, old); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(ctx, e.d, `INSERT INTO oauth_grants (id, user_id, client_id, resource, scopes, redirect_uri) SELECT 'g-' || id, 'u1', id, $1, '[]', $2 FROM oauth_clients WHERE origin = 'register' AND id <> 'r2'`, mcpURL, appCB); err != nil {
		t.Fatal(err)
	}

	register().Status(http.StatusCreated)
	if ids, err := db.Query[string](ctx, e.d, `SELECT id FROM oauth_clients WHERE id IN ('r1', 'r2')`); err != nil || !slices.Equal(ids, []string{"r1"}) {
		t.Fatalf("left %v, %v", ids, err)
	}

	// Every registered client holds a grant: 503.
	if _, err := db.Exec(ctx, e.d, `INSERT INTO oauth_grants (id, user_id, client_id, resource, scopes, redirect_uri) SELECT 'g-' || id, 'u1', id, $1, '[]', $2 FROM oauth_clients WHERE origin = 'register' AND NOT EXISTS (SELECT 1 FROM oauth_grants WHERE oauth_grants.client_id = oauth_clients.id)`, mcpURL, appCB); err != nil {
		t.Fatal(err)
	}

	if r := register().Status(http.StatusServiceUnavailable); !strings.Contains(r.Body, `"temporarily_unavailable"`) {
		t.Fatalf("body %s", r.Body)
	}
}

// testEvicted checks Approve grants nothing to a registered client removed
// since its consent page, as an eviction would.
func (s *suite) testEvicted(t T) {
	e := s.setup(t, map[string]any{"OAuthIssuerRegistration": true})
	req := httptest.NewRequest(http.MethodPost, "https://example.test/oauth/register", strings.NewReader(`{"redirect_uris":["`+appCB+`"],"token_endpoint_auth_method":"none"}`))
	req.Header.Set("Content-Type", "application/json")
	var reg map[string]any
	webtest.New(t, e.router).Do(req).Status(http.StatusCreated).JSON(&reg)
	id := reg["client_id"].(string)
	c := e.authorize(t, id)
	if _, err := db.Exec(t.Context(), e.d, `DELETE FROM oauth_clients WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}

	post(e.user, "/approve", url.Values{oauth.FormField: {c.Form}, "grant": {"apps:read"}}, "", "").Status(http.StatusUnprocessableEntity)
	if n, err := db.Query[string](t.Context(), e.d, `SELECT id FROM oauth_grants`); err != nil || len(n) != 0 {
		t.Fatalf("grants %v, %v", n, err)
	}
}
