package oauthtest

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/oauth"
	"go.vel.build/velocity/web"
	"go.vel.build/velocity/webtest"
)

// The Connector's URLs in the suite.
const (
	connectCB = "https://app.test/connect/cb"
	clientDoc = "https://app.test/oauth-client.json"
)

// connectorTests are the Connector's tests, which Run runs too.
func (s *suite) connectorTests() map[string]func(t T) {
	return map[string]func(t T){
		"Connect":     s.testConnect,
		"Unconfirmed": s.testUnconfirmed,
		"FakeServer":  s.testFakeServer,
		"Refreshes":   s.testRefreshes,
		"UserRefused": s.testUserRefused,
		"Service":     s.testService,
		"Coalesce":    s.testCoalesce,
		"Lease":       s.testLease,
		"ConnDBError": s.testConnectorDBError,
		"NoDocument":  s.testNoDocument,
		"Tabs":        s.testTabs,
		"Backoff":     s.testBackoff,
		"OneRegister": s.testOneRegistration,
		"Disconnect":  s.testDisconnectRace,
		"MixUp":       s.testMixUp,
		"MixUp2":      s.testMixUp2,
		"ForgedMark":  s.testForgedMark,
		"SecMixUp":    s.testSecMixUp,
		"Bounds":      s.testBounds,
	}
}

// connectorFields are the Connector's settings in the suite.
func connectorFields(more map[string]any) map[string]any {
	f := map[string]any{"Name": "Demo App", "OAuthConnectorRedirectURL": connectCB, "OAuthConnectorMetadataURL": clientDoc}
	maps.Copy(f, more)

	return f
}

// connector returns an env with the Connector on, its settings changed by
// more, and opts.
func (s *suite) connector(t testing.TB, more map[string]any, opts ...oauth.Option) *env {
	t.Helper()

	return s.setupOn(t, s.migrated(t), connectorFields(more), opts...)
}

// mountConnector mounts the Connector's routes behind users:
//
//	GET /connect/start  Start for ?resource, ?issuer and ?metadata
//	GET /connect/cb     Finish, its answer kept in conn and finished, and
//	                    each unpaired issuer's /connect/cb/{issuer}
func (e *env) mountConnector(users web.Middleware) {
	c := e.svc.Connector
	c.Mount(e.router)
	e.router.Handle("GET /connect/start", func(w http.ResponseWriter, r *http.Request) error {
		user, _ := auth.User(r)
		q := r.URL.Query()
		return c.Start(w, r, user, oauth.Challenge{Resource: q.Get("resource"), Issuer: q.Get("issuer"), Metadata: q.Get("metadata"), Scopes: strings.Fields(q.Get("scope"))})
	}, users)
	finish := func(w http.ResponseWriter, r *http.Request) error {
		user, _ := auth.User(r)
		e.conn, e.finished = c.Finish(w, r, user)
		return nil
	}
	e.router.Handle("GET /connect/cb", finish, users)
	e.router.Handle("GET /connect/cb/{issuer}", finish, users)
}

// pathOf returns the path and query of u.
func pathOf(t testing.TB, u string) string {
	t.Helper()
	p, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}

	return p.RequestURI()
}

// start starts a connection to resource as u1 through the route and
// returns where it sends the browser.
func (e *env) start(t testing.TB, resource string, more url.Values) *url.URL {
	t.Helper()
	v := url.Values{"resource": {resource}}
	maps.Copy(v, more)
	r := e.user.Get("/connect/start?" + v.Encode()).Status(http.StatusFound)
	loc, err := url.Parse(r.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}

	return loc
}

// connect runs a whole connection to resource through the app's own
// Issuer, as u1 granting apps:read, and fails t unless Finish kept it.
func (e *env) connect(t testing.TB, resource string, more url.Values) {
	t.Helper()
	loc := e.start(t, resource, more)
	e.user.Get(loc.RequestURI()).Status(http.StatusOK)
	r := post(e.user, "/approve", url.Values{oauth.FormField: {e.consent.Form}, "grant": {"apps:read"}}, "", "").Status(http.StatusSeeOther)
	e.user.Get(pathOf(t, r.Header.Get("Location"))).Status(http.StatusOK)
	if e.finished != nil {
		t.Fatalf("Finish = %v", e.finished)
	}
}

// expire makes every kept token end within ConnectorRefresh.
func (e *env) expire(t testing.TB) {
	t.Helper()
	if _, err := db.Exec(t.Context(), e.d, `UPDATE oauth_tokens SET expires_at = $1, updated_at = $2`, time.Now().Add(30*time.Second).UTC(), time.Now().Add(-time.Hour).UTC()); err != nil {
		t.Fatal(err)
	}
}

// testConnect checks a whole connection through the app's own Issuer with
// a metadata document client: Finish, the token at the Resource, refresh,
// Connections, and Disconnect revoking at the Issuer.
func (s *suite) testConnect(t T) {
	var conns testkit.Got[oauth.Connected]
	var gone testkit.Got[oauth.Disconnected]
	stop := testkit.Events(t, conns.Listener(), gone.Listener())
	e := s.connector(t, nil, oauth.Pair(mcpURL, iss))
	ctx := t.Context()
	e.connect(t, mcpURL, nil)

	// The consent named this app's document client, and Finish kept it.
	if e.consent.ClientHost != "app.test" || e.consent.Client.Name != "Demo App" {
		t.Fatalf("consent %+v", e.consent)
	}

	c := e.conn
	if c.Owner != "u1" || c.Resource != mcpURL || c.Issuer != iss || c.ClientID != clientDoc+"/"+segment(iss) || !slices.Equal(c.Scopes, []string{"apps:read"}) || !c.Refreshable || time.Until(c.Expires) < 14*time.Minute {
		t.Fatalf("connection %+v", c)
	}

	// The token works at the Resource, as the client.
	src := e.svc.Connector.Source("u1", mcpURL)
	tok, err := src.Token(ctx)
	if err != nil || src.Resource() != mcpURL {
		t.Fatalf("Token = %v", err)
	}

	webtest.New(t, e.router).Bearer(tok.Reveal()).Get("/mcp").Status(http.StatusOK)
	if e.last.caller.ID != clientDoc+"/"+segment(iss) || e.last.user != "u1" {
		t.Fatalf("seen %+v", e.last)
	}

	// Near its end it is refreshed, once; then kept.
	calls := e.docs.count(iss + "/oauth/token")
	e.expire(t)
	fresh, err := src.Token(ctx)
	if err != nil || fresh == tok || e.docs.count(iss+"/oauth/token") != calls+1 {
		t.Fatalf("refresh = %v after %d calls", err, e.docs.count(iss+"/oauth/token")-calls)
	}

	if again, _ := src.Token(ctx); again != fresh {
		t.Fatal("refreshed again")
	}

	webtest.New(t, e.router).Bearer(fresh.Reveal()).Get("/mcp").Status(http.StatusOK)
	if list, err := e.svc.Connector.Connections(ctx, "u1"); err != nil || len(list) != 1 || list[0].Resource != mcpURL {
		t.Fatalf("Connections = %+v, %v", list, err)
	}

	// Disconnect revokes the grant at the Issuer.
	if err := e.svc.Connector.Disconnect(ctx, "u1", mcpURL); err != nil {
		t.Fatal(err)
	}

	if grants, _ := e.svc.Issuer.Grants(ctx, "u1"); len(grants) != 0 {
		t.Fatalf("grants %+v", grants)
	}

	if err := e.svc.Connector.Disconnect(ctx, "u1", mcpURL); err == nil {
		t.Fatal("Disconnect twice")
	}

	if _, err := src.Token(ctx); !isConsent(err) {
		t.Fatalf("Token after Disconnect = %v", err)
	}

	stop()
	if l := conns.List(); len(l) != 1 || l[0] != (oauth.Connected{Owner: "u1", Resource: mcpURL, Issuer: iss}) {
		t.Fatalf("connected %+v", l)
	}

	if l := gone.List(); len(l) != 1 || l[0] != (oauth.Disconnected{Owner: "u1", Resource: mcpURL, Issuer: iss}) {
		t.Fatalf("disconnected %+v", l)
	}
}

// isConsent reports whether err is a *ConsentNeeded.
func isConsent(err error) bool {
	_, ok := errors.AsType[*oauth.ConsentNeeded](err)

	return ok
}

// startDirect calls Start for owner and ch, and returns its error and
// where it sent the browser.
func (e *env) startDirect(owner string, ch oauth.Challenge) (error, string) {
	w := httptest.NewRecorder()
	err := e.svc.Connector.Start(w, httptest.NewRequest(http.MethodGet, "/", nil), owner, ch)

	return err, w.Header().Get("Location")
}

// testUnconfirmed checks a resource no Pair names: its metadata, found in
// each order, names the issuer, which only a confirmation lets Start use.
func (s *suite) testUnconfirmed(t T) {
	e := s.connector(t, nil)
	f := newFake("prm.fake")
	e.docs.host("prm.fake", f)
	unconfirmed := func(err error, issuer string) {
		t.Helper()
		if u, ok := errors.AsType[*oauth.IssuerUnconfirmed](err); !ok || u.Issuer != issuer {
			t.Fatalf("Start = %v, want IssuerUnconfirmed %s", err, issuer)
		}
	}

	// The Resource's own metadata, path inserted.
	err, _ := e.startDirect("u1", oauth.Challenge{Resource: mcpURL})
	unconfirmed(err, iss)
	err, _ = e.startDirect("u2", oauth.Challenge{Resource: mcpURL, Issuer: "https://other.test"})
	unconfirmed(err, iss)
	err, _ = e.startDirect("u2", oauth.Challenge{Resource: mcpURL, Metadata: "https://app.test/.well-known/oauth-protected-resource/mcp"})
	unconfirmed(err, iss)

	// Confirmed: the flow goes, and works end to end.
	err, loc := e.startDirect("u1", oauth.Challenge{Resource: mcpURL, Issuer: iss})
	if err != nil || !strings.HasPrefix(loc, iss+"/oauth/authorize?") {
		t.Fatalf("Start = %v, %q", err, loc)
	}

	e.connect(t, mcpURL, url.Values{"issuer": {iss}})

	// Metadata only at the host's root; metadata naming another resource,
	// not decoding, failing, missing; an http metadata URL.
	f.prmAtRoot = true
	err, _ = e.startDirect("u1", oauth.Challenge{Resource: "https://prm.fake/api"})
	unconfirmed(err, "https://prm.fake")
	for _, tc := range []struct {
		resource string
		set      func()
	}{
		{"https://prm.fake/other", func() {}},
		{"https://prm.fake/api", func() { f.prmBody = "nope" }},
		{"https://prm.fake/api", func() { f.prmBody, f.status = "", http.StatusBadGateway }},
		{"https://prm.fake/api", func() { f.status, f.prmAtRoot = 0, false }},
	} {
		tc.set()
		if err, _ := e.startDirect("u3", oauth.Challenge{Resource: tc.resource}); err == nil || isUnconfirmed(err) {
			t.Errorf("Start %s = %v", tc.resource, err)
		}
	}

	if err, _ := e.startDirect("u1", oauth.Challenge{Resource: mcpURL, Metadata: "http://app.test/prm"}); !errors.Is(err, oauth.ErrNotHTTPS) {
		t.Fatalf("Start with http metadata = %v", err)
	}

	// A bad resource or no owner; then past the owner's starts.
	for _, ch := range []oauth.Challenge{{Resource: "http://api.test"}, {Resource: mcpURL + "/"}} {
		if err, _ := e.startDirect("u1", ch); err == nil {
			t.Errorf("Start %+v", ch)
		}
	}

	if err, _ := e.startDirect("", oauth.Challenge{Resource: mcpURL}); err == nil {
		t.Fatal("Start with no owner")
	}

	for range 10 {
		_, _ = e.startDirect("u9", oauth.Challenge{Resource: mcpURL})
	}

	if err, _ := e.startDirect("u9", oauth.Challenge{Resource: mcpURL}); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("Start past the limit = %v", err)
	}
}

// isUnconfirmed reports whether err is an *IssuerUnconfirmed.
func isUnconfirmed(err error) bool {
	_, ok := errors.AsType[*oauth.IssuerUnconfirmed](err)

	return ok
}

// fake is an authorization server and a resource on one host, each part
// changed by its fields.
type fake struct {
	mu   sync.Mutex
	host string
	// md is the server metadata; oidcOnly serves it at OpenID's URL only.
	md       map[string]any
	oidcOnly bool
	// prmAtRoot serves resource metadata for https://<host>/api at the
	// root well-known URL; prmBody replaces its body; status answers every
	// request.
	prmAtRoot bool
	prmBody   string
	status    int
	// token answers the token endpoint; nil answers an opaque token.
	token func(form url.Values, r *http.Request) (int, map[string]any)
	// calls counts token requests, revoked the tokens revoked,
	// registrations the clients registered.
	calls         int
	revoked       []string
	registrations int
	// basic is the last Basic credential the token endpoint got.
	basic string
	// drop cuts the connection of token and revoke requests; register,
	// when set, answers registration.
	drop     bool
	register func() (int, any)
	// revokeStatus, when set, answers revocation.
	revokeStatus int
	// forms are the token endpoint's forms.
	forms []url.Values
}

// newFake returns a fake on host with full metadata.
func newFake(host string) *fake {
	base := "https://" + host
	return &fake{host: host, md: map[string]any{
		"issuer": base, "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token", "revocation_endpoint": base + "/revoke",
		"registration_endpoint": base + "/register", "response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"},
		"authorization_response_iss_parameter_supported": true,
	}}
}

// set changes the metadata member k to v; nil deletes it.
func (f *fake) set(k string, v any) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if v == nil {
		delete(f.md, k)
		return
	}

	f.md[k] = v
}

// ServeHTTP answers r.
func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}

	base := "https://" + f.host
	write := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}

	switch p := r.URL.Path; {
	case p == "/.well-known/oauth-authorization-server" && !f.oidcOnly, p == "/.well-known/openid-configuration":
		write(http.StatusOK, f.md)
	case p == "/.well-known/oauth-protected-resource" && f.prmAtRoot:
		if f.prmBody != "" {
			w.Write([]byte(f.prmBody))
			return
		}

		write(http.StatusOK, map[string]any{"resource": base + "/api", "authorization_servers": []string{base}})
	case f.drop && (p == "/token" || p == "/revoke"):
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	case p == "/token":
		_ = r.ParseForm()
		f.calls++
		f.forms = append(f.forms, r.PostForm)
		id, secret, _ := r.BasicAuth()
		f.basic = id + ":" + secret
		if f.token != nil {
			status, v := f.token(r.PostForm, r)
			write(status, v)
			return
		}

		write(http.StatusOK, map[string]any{"access_token": "at-" + r.PostForm.Get("grant_type"), "token_type": "Bearer", "expires_in": 3600, "refresh_token": "rt1", "scope": "x"})
	case p == "/revoke":
		_ = r.ParseForm()
		f.revoked = append(f.revoked, r.PostForm.Get("token"))
		if f.revokeStatus != 0 {
			w.WriteHeader(f.revokeStatus)
		}
	case p == "/register" && f.register != nil:
		write(f.register())
	case p == "/register":
		f.registrations++
		write(http.StatusCreated, map[string]any{"client_id": "dyn", "client_secret": "dsec"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// jwt2 returns an unsigned JWT-shaped token whose aud is a list holding
// aud.
func jwt2(aud string) string {
	enc := base64.RawURLEncoding.EncodeToString

	return enc([]byte(`{"alg":"EdDSA"}`)) + "." + enc([]byte(`{"aud":["x","`+aud+`"]}`)) + "." + enc([]byte("sig"))
}

// jwt returns an unsigned JWT-shaped token whose aud is aud; the Connector
// reads its aud only.
func jwt(aud string) string {
	enc := base64.RawURLEncoding.EncodeToString

	return enc([]byte(`{"alg":"EdDSA"}`)) + "." + enc([]byte(`{"aud":"`+aud+`"}`)) + "." + enc([]byte("sig"))
}

// callback finishes the flow started at loc as the server would answer
// with q, and returns Finish's error.
func (e *env) callback(t testing.TB, loc *url.URL, q url.Values) error {
	t.Helper()
	if !q.Has("state") {
		q.Set("state", loc.Query().Get("state"))
	}

	e.user.Get(pathOf(t, loc.Query().Get("redirect_uri")) + "?" + q.Encode()).Status(http.StatusOK)

	return e.finished
}

// testFakeServer checks the Connector against other servers: a Registered
// client only with its Pair, the RFC 9207 table, a token for another
// audience, RFC 7591, missing PKCE, http endpoints, OpenID discovery, and
// no client at all.
func (s *suite) testFakeServer(t T) {
	e := s.connector(t, map[string]any{"OAuthConnectorRegistration": true},
		oauth.Pair("https://api.fake/r", "https://as.fake"), oauth.Registered("https://as.fake", "conf", config.NewSecret("s3cret")),
		oauth.Pair("https://api.fake/r2", "https://as2.fake"), oauth.Pair("https://api.fake/r3", "https://as3.fake"),
		oauth.Pair("https://api.fake/r4", "https://as4.fake"), oauth.Pair("https://api.fake/r5", "https://as5.fake"), oauth.Pair("https://api.fake/r6", "https://as6.fake"),
		oauth.Pair("https://api.fake/r7", "https://as7.fake"), oauth.Pair("https://api.fake/r9", "https://as9.fake"))
	as := newFake("as.fake")
	as2, as3, as4, as5, as6 := newFake("as2.fake"), newFake("as3.fake"), newFake("as4.fake"), newFake("as5.fake"), newFake("as6.fake")
	for _, f := range []*fake{as, as2, as3, as4, as5, as6} {
		e.docs.host(f.host, f)
	}

	// The Registered client, with its Pair, by Basic; the code, verifier
	// and resource go with it.
	loc := e.start(t, "https://api.fake/r", nil)
	if loc.Query().Get("client_id") != "conf" || loc.Host != "as.fake" || loc.Query().Get("code_challenge_method") != "S256" || loc.Query().Get("resource") != "https://api.fake/r" {
		t.Fatalf("Location %v", loc)
	}

	if err := e.callback(t, loc, url.Values{"code": {"c1"}, "iss": {"https://as.fake"}}); err != nil || as.basic != "conf:s3cret" || e.conn.Issuer != "https://as.fake" || !slices.Equal(e.conn.Scopes, []string{"x"}) {
		t.Fatalf("Finish = %v, basic %q, connection %+v", err, as.basic, e.conn)
	}

	form := as.forms[len(as.forms)-1]
	if form.Get("code") != "c1" || len(form.Get("code_verifier")) < 43 || form.Get("resource") != "https://api.fake/r" || form.Get("redirect_uri") != connectCB {
		t.Fatalf("form %v", form)
	}

	// RFC 9207: another iss, none from a server that sends it, an error,
	// another state.
	for _, q := range []url.Values{{"code": {"c"}, "iss": {"https://evil.test"}}, {"code": {"c"}}, {"error": {"access_denied"}, "iss": {"https://as.fake"}}, {"code": {"c"}, "state": {"forged"}}} {
		if err := e.callback(t, e.start(t, "https://api.fake/r", nil), q); err == nil {
			t.Errorf("Finish %v = nil", q)
		}
	}

	if err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://evil.test"}}); !errors.Is(err, oauth.ErrIssuer) {
		t.Fatalf("Finish with another iss = %v", err)
	}

	// A server that does not send iss, though it takes metadata documents:
	// no document client, a registered one, and then no iss is fine.
	as2.set("authorization_response_iss_parameter_supported", nil)
	as2.set("client_id_metadata_document_supported", true)
	loc = e.start(t, "https://api.fake/r2", nil)
	if err := e.callback(t, loc, url.Values{"code": {"c2"}}); err != nil || loc.Query().Get("client_id") != "dyn" || loc.Query().Get("redirect_uri") != connectCB+"/"+segment("https://as2.fake") || as2.basic != "dyn:dsec" {
		t.Fatalf("Finish = %v, client %q, basic %q", err, loc.Query().Get("client_id"), as2.basic)
	}

	// A token for another audience is dropped and revoked.
	as.token = func(url.Values, *http.Request) (int, map[string]any) {
		return http.StatusOK, map[string]any{"access_token": jwt("https://other.test"), "token_type": "Bearer", "refresh_token": "rt-x"}
	}
	if err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); !errors.Is(err, oauth.ErrAudience) || !slices.Equal(as.revoked, []string{"rt-x", jwt("https://other.test")}) {
		t.Fatalf("Finish = %v, revoked %v", err, as.revoked)
	}

	// A JWT for this resource is kept; a refused or broken token answer
	// fails Finish.
	for _, tc := range []struct {
		status int
		body   map[string]any
		ok     bool
	}{
		{http.StatusOK, map[string]any{"access_token": jwt("https://api.fake/r"), "token_type": "bearer"}, true},
		{http.StatusOK, map[string]any{"access_token": "a.b.c", "token_type": "Bearer"}, false},
		{http.StatusOK, map[string]any{"access_token": jwt2("https://api.fake/r"), "token_type": "Bearer"}, true},
		{http.StatusBadRequest, map[string]any{"error": "invalid_grant"}, false},
		{http.StatusOK, map[string]any{"access_token": "x", "token_type": "MAC"}, false},
	} {
		as.token = func(url.Values, *http.Request) (int, map[string]any) { return tc.status, tc.body }
		err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://as.fake"}})
		if (err == nil) != tc.ok {
			t.Errorf("Finish with %d %v = %v", tc.status, tc.body, err)
		}

		if err != nil && tc.status == http.StatusBadRequest && !strings.Contains(err.Error(), "400 invalid_grant") {
			t.Errorf("error %q", err)
		}
	}

	as.token = nil

	// A token endpoint that cuts the connection; then a revocation that
	// does, for a token of another audience.
	as.drop = true
	if err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); err == nil {
		t.Fatal("Finish with a cut connection")
	}

	as.drop = false

	// Scopes asked go in the request; an authorize endpoint with a query
	// keeps it.
	as9 := newFake("as9.fake")
	as9.set("authorization_endpoint", "https://as9.fake/authorize?tenant=t1")
	as9.set("client_id_metadata_document_supported", true)
	e.docs.host("as9.fake", as9)
	if loc := e.start(t, "https://api.fake/r9", url.Values{"scope": {"a b"}}); loc.Query().Get("scope") != "a b" || loc.Query().Get("tenant") != "t1" {
		t.Fatalf("Location %v", loc)
	}

	// RFC 7591 at a server with no document support: once, kept, then its
	// secret by Basic.
	for range 2 {
		loc = e.start(t, "https://api.fake/r3", nil)
	}

	if as3.registrations != 1 || loc.Query().Get("client_id") != "dyn" {
		t.Fatalf("%d registrations, client %q", as3.registrations, loc.Query().Get("client_id"))
	}

	if err := e.callback(t, loc, url.Values{"code": {"c3"}, "iss": {"https://as3.fake"}}); err != nil || as3.basic != "dyn:dsec" {
		t.Fatalf("Finish = %v, basic %q", err, as3.basic)
	}

	// A registration refused, or naming no client.
	for _, answer := range []func() (int, any){
		func() (int, any) { return http.StatusBadRequest, map[string]any{"error": "invalid_client_metadata"} },
		func() (int, any) { return http.StatusCreated, map[string]any{} },
	} {
		fresh := newFake("as7.fake")
		fresh.register = answer
		e.docs.host("as7.fake", fresh)
		if err, _ := e.startDirect("u2", oauth.Challenge{Resource: "https://api.fake/r7"}); err == nil {
			t.Error("Start with a failed registration")
		}
	}

	// The Registered client only with its Pair: a resource whose metadata
	// names as.fake, confirmed, gets a registered client instead.
	as.prmAtRoot = true
	for range 2 {
		err, loc2 := e.startDirect("u1", oauth.Challenge{Resource: "https://as.fake/api", Issuer: "https://as.fake"})
		if err != nil || strings.Contains(loc2, "client_id=conf") || !strings.Contains(loc2, "client_id=dyn") {
			t.Fatalf("Start = %v, %q", err, loc2)
		}
	}

	// No PKCE, http endpoints, OpenID discovery only, no client at all.
	as4.set("code_challenge_methods_supported", []string{"plain"})
	if err, _ := e.startDirect("u1", oauth.Challenge{Resource: "https://api.fake/r4"}); !errors.Is(err, oauth.ErrNoPKCE) {
		t.Fatalf("Start with no PKCE = %v", err)
	}

	as5.set("token_endpoint", "http://as5.fake/token")
	if err, _ := e.startDirect("u1", oauth.Challenge{Resource: "https://api.fake/r5"}); !errors.Is(err, oauth.ErrNotHTTPS) {
		t.Fatalf("Start with http endpoints = %v", err)
	}

	as6.oidcOnly = true
	as6.set("registration_endpoint", nil)
	if err, _ := e.startDirect("u1", oauth.Challenge{Resource: "https://api.fake/r6"}); err == nil || !strings.Contains(err.Error(), "no client") {
		t.Fatalf("Start with no client = %v", err)
	}

	// A server that cannot be reached.
	e.docs.host("as6.fake", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	if err, _ := e.startDirect("u1", oauth.Challenge{Resource: "https://api.fake/r8", Issuer: "https://as6.fake"}); err == nil {
		t.Fatal("Start of a resource with no metadata")
	}
}

// testRefreshes checks refresh at another server: a new token with no
// refresh token keeps the old one, a refused refresh token drops the
// connection, a server error keeps it, a token for another audience drops
// it, and a connection with no refresh token keeps its token to its end.
func (s *suite) testRefreshes(t T) {
	e := s.connector(t, nil, oauth.Pair("https://api.fake/r", "https://as.fake"), oauth.Registered("https://as.fake", "conf", config.Secret{}))
	as := newFake("as.fake")
	e.docs.host("as.fake", as)
	ctx := t.Context()
	src := e.svc.Connector.Source("u1", "https://api.fake/r")
	connect := func() {
		t.Helper()
		if err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); err != nil {
			t.Fatal(err)
		}
	}
	refreshWith := func(status int, body map[string]any) (config.Secret, error) {
		as.token = func(form url.Values, _ *http.Request) (int, map[string]any) { return status, body }
		e.expire(t)
		return src.Token(ctx)
	}

	// A public Registered client names itself in the form.
	connect()
	if as.forms[0].Get("client_id") != "conf" || as.basic != ":" {
		t.Fatalf("form %v, basic %q", as.forms[0], as.basic)
	}

	// A new token and no refresh token: the old refresh token is kept.
	if tok, err := refreshWith(http.StatusOK, map[string]any{"access_token": "at2", "token_type": "Bearer"}); err != nil || tok.Reveal() != "at2" || as.forms[1].Get("refresh_token") != "rt1" {
		t.Fatalf("refresh = %q, %v", tok, err)
	}

	if list, _ := e.svc.Connector.Connections(ctx, "u1"); len(list) != 1 || !list[0].Refreshable || !slices.Equal(list[0].Scopes, []string{"x"}) {
		t.Fatalf("connections %+v", list)
	}

	// A server error: an error, and the connection stays.
	if _, err := refreshWith(http.StatusInternalServerError, map[string]any{}); err == nil || isConsent(err) || !strings.Contains(err.Error(), "500") {
		t.Fatalf("refresh on a server error = %v", err)
	}

	// A process whose metadata is not kept and cannot fetch it: an error.
	other := s.setupOn(t, e.d, connectorFields(nil), oauth.Pair("https://api.fake/r", "https://as.fake"), oauth.Registered("https://as.fake", "conf", config.Secret{}))
	other.docs.host("as.fake", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	e.expire(t)
	if _, err := other.svc.Connector.Source("u1", "https://api.fake/r").Token(ctx); err == nil || isConsent(err) {
		t.Fatalf("refresh with no metadata = %v", err)
	}

	// A refresh whose connection is cut: an error, and the connection
	// stays.
	as.drop = true
	e.expire(t)
	if _, err := src.Token(ctx); err == nil || isConsent(err) {
		t.Fatalf("refresh cut = %v", err)
	}

	as.drop = false

	// A refresh refused for another reason: an error, and the connection
	// stays.
	if _, err := refreshWith(http.StatusUnauthorized, map[string]any{"error": "invalid_client"}); err == nil || isConsent(err) {
		t.Fatalf("refresh refused invalid_client = %v", err)
	}

	if list, _ := e.svc.Connector.Connections(ctx, "u1"); len(list) != 1 {
		t.Fatalf("connections %+v", list)
	}

	// A refused refresh token: consent, and the connection is gone.
	if _, err := refreshWith(http.StatusBadRequest, map[string]any{"error": "invalid_grant"}); !isConsent(err) {
		t.Fatalf("refused refresh = %v", err)
	}

	if list, _ := e.svc.Connector.Connections(ctx, "u1"); len(list) != 0 {
		t.Fatalf("connections %+v", list)
	}

	// A token for another audience: dropped, revoked, though the
	// revocation is refused.
	as.token = nil
	as.revokeStatus = http.StatusBadRequest
	connect()
	if _, err := refreshWith(http.StatusOK, map[string]any{"access_token": jwt("https://other.test"), "token_type": "Bearer"}); !errors.Is(err, oauth.ErrAudience) || !strings.Contains(e.logs.String(), "revocation refused") {
		t.Fatalf("refresh for another audience = %v", err)
	}

	as.revokeStatus = 0

	// No refresh token: the token is kept to its end, then consent.
	as.token = func(url.Values, *http.Request) (int, map[string]any) {
		return http.StatusOK, map[string]any{"access_token": "only", "token_type": "Bearer", "expires_in": 30}
	}
	connect()
	if tok, err := src.Token(ctx); err != nil || tok.Reveal() != "only" {
		t.Fatalf("Token = %q, %v", tok, err)
	}

	if _, err := db.Exec(ctx, e.d, `UPDATE oauth_tokens SET expires_at = $1`, time.Now().Add(-time.Second).UTC()); err != nil {
		t.Fatal(err)
	}

	if _, err := src.Token(ctx); !isConsent(err) {
		t.Fatalf("Token past its end = %v", err)
	}

	// Disconnect when the revocation endpoint cuts the connection still
	// deletes it.
	as.token = nil
	connect()
	as.drop = true
	if err := e.svc.Connector.Disconnect(ctx, "u1", "https://api.fake/r"); err != nil {
		t.Fatalf("Disconnect = %v", err)
	}

	as.drop = false

	// Disconnect of a connection whose server is gone still deletes it.
	as.token = nil
	connect()
	gone := s.setupOn(t, e.d, connectorFields(nil), oauth.Pair("https://api.fake/r", "https://as.fake"), oauth.Registered("https://as.fake", "conf", config.Secret{}))
	gone.docs.host("as.fake", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	if err := gone.svc.Connector.Disconnect(ctx, "u1", "https://api.fake/r"); err != nil || !strings.Contains(gone.logs.String(), "tokens not revoked") {
		t.Fatalf("Disconnect = %v, logs %s", err, gone.logs.String())
	}
}

// testUserRefused checks a user source's Refused: the first 401 ends the
// token so the next Token refreshes; a second 401, and a 403
// insufficient_scope, need consent with the scopes unioned; other answers
// are errors.
func (s *suite) testUserRefused(t T) {
	e := s.connector(t, nil, oauth.Pair(mcpURL, iss))
	e.connect(t, mcpURL, nil)
	ctx := t.Context()
	src := e.svc.Connector.Source("u1", mcpURL)
	first, _ := src.Token(ctx)
	answer := func(status int, challenge string) *http.Response {
		return &http.Response{StatusCode: status, Header: http.Header{"Www-Authenticate": {challenge}}}
	}
	invalid := answer(http.StatusUnauthorized, `Bearer error="invalid_token", scope="apps:write"`)

	// The first 401 invalid_token for the token ends it; a second for the
	// same token needs consent.
	if err := src.Refused(ctx, first, invalid); err != nil {
		t.Fatalf("first 401 = %v", err)
	}

	cn, ok := errors.AsType[*oauth.ConsentNeeded](src.Refused(ctx, first, invalid))
	if !ok || cn.Owner != "u1" || cn.Resource != mcpURL || !slices.Equal(cn.Scopes, []string{"apps:read", "apps:write"}) {
		t.Fatalf("second 401 = %+v", cn)
	}

	// The next Token refreshes; a refusal of the old token is ignored, and
	// the new token's first 401 counts afresh.
	next, err := src.Token(ctx)
	if err != nil || next == first {
		t.Fatalf("Token after a 401 = %v", err)
	}

	if err := src.Refused(ctx, first, invalid); err != nil {
		t.Fatalf("401 of an old token = %v", err)
	}

	if err := src.Refused(ctx, next, invalid); err != nil {
		t.Fatalf("first 401 of the new token = %v", err)
	}

	// A 401 with no invalid_token, and a 403 insufficient_scope, need
	// consent; anything else is an error.
	fresh := e.svc.Connector.Source("u1", mcpURL)
	tok, _ := fresh.Token(ctx)
	for _, resp := range []*http.Response{answer(http.StatusUnauthorized, `Bearer`), answer(http.StatusForbidden, `Bearer error="insufficient_scope", scope="apps:write"`)} {
		if !isConsent(fresh.Refused(ctx, tok, resp)) {
			t.Errorf("Refused %d = not consent", resp.StatusCode)
		}
	}

	if err := fresh.Refused(ctx, tok, answer(http.StatusTeapot, "")); err == nil || isConsent(err) {
		t.Fatalf("418 = %v", err)
	}

	// A source of a resource that is not canonical.
	for _, src := range []oauth.Source{e.svc.Connector.Source("u1", "http://api.test"), e.svc.Connector.Service("https://api.test/"), oauth.Static("api.test", config.NewSecret("k"))} {
		if _, err := src.Token(ctx); err == nil {
			t.Errorf("Token of %q = nil", src.Resource())
		}
	}
}

// testService checks Service: the client credentials grant at the paired
// issuer as the Registered client, kept until it nears its end, Refused,
// a token for another audience, and a resource with no Pair.
func (s *suite) testService(t T) {
	e := s.connector(t, nil, oauth.Pair("https://api.fake/r", "https://as.fake"), oauth.Registered("https://as.fake", "svc", config.NewSecret("s3cret")))
	as := newFake("as.fake")
	e.docs.host("as.fake", as)
	ctx := t.Context()
	src := e.svc.Connector.Service("https://api.fake/r", "jobs")

	// Fetched once, kept.
	for range 2 {
		if tok, err := src.Token(ctx); err != nil || tok.Reveal() != "at-client_credentials" || src.Resource() != "https://api.fake/r" {
			t.Fatalf("Token = %q, %v", tok, err)
		}
	}

	if f := as.forms[0]; as.calls != 1 || as.basic != "svc:s3cret" || f.Get("scope") != "jobs" || f.Get("resource") != "https://api.fake/r" {
		t.Fatalf("%d calls, basic %q, form %v", as.calls, as.basic, f)
	}

	// A refusal of another token is ignored; the first 401 invalid_token
	// drops it, the next Token fetches, and a 401 of no invalid_token or a
	// 403 need consent.
	resp := &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{"Www-Authenticate": {`Bearer error="invalid_token"`}}}
	if err := src.Refused(ctx, config.NewSecret("other"), resp); err != nil {
		t.Fatalf("401 of another token = %v", err)
	}

	if err := src.Refused(ctx, config.NewSecret("at-client_credentials"), resp); err != nil {
		t.Fatalf("first 401 = %v", err)
	}

	tok, _ := src.Token(ctx)
	if as.calls != 2 || !isConsent(src.Refused(ctx, tok, &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}})) || !isConsent(src.Refused(ctx, tok, &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}})) {
		t.Fatalf("%d calls", as.calls)
	}

	if err := src.Refused(ctx, tok, resp); err != nil {
		t.Fatalf("first 401 of the new token = %v", err)
	}

	if err := src.Refused(ctx, tok, resp); err == nil {
		t.Fatal("401 of a dropped token")
	}

	// A token for another audience; a refused grant; no Pair; no server.
	as.token = func(url.Values, *http.Request) (int, map[string]any) {
		return http.StatusOK, map[string]any{"access_token": jwt("https://other.test"), "token_type": "Bearer", "expires_in": 60}
	}
	if _, err := e.svc.Connector.Service("https://api.fake/r", "other").Token(ctx); !errors.Is(err, oauth.ErrAudience) {
		t.Fatalf("Token for another audience = %v", err)
	}

	as.token = func(url.Values, *http.Request) (int, map[string]any) {
		return http.StatusUnauthorized, map[string]any{"error": "invalid_client"}
	}
	if _, err := e.svc.Connector.Service("https://api.fake/r", "x").Token(ctx); err == nil {
		t.Fatal("Token with a refused grant")
	}

	if _, err := e.svc.Connector.Service("https://api.fake/none").Token(ctx); err == nil {
		t.Fatal("Service with no Pair")
	}

	e.docs.host("as.fake", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	e2 := s.connector(t, nil, oauth.Pair("https://api.fake/r", "https://as.fake"), oauth.Registered("https://as.fake", "svc", config.Secret{}))
	e2.docs.host("as.fake", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	if _, err := e2.svc.Connector.Service("https://api.fake/r").Token(ctx); err == nil {
		t.Fatal("Service with no server")
	}
}

// testCoalesce checks callers that need a refresh at once in one process
// share one refresh.
func (s *suite) testCoalesce(t T) {
	e := s.connector(t, nil, oauth.Pair(mcpURL, iss))
	e.connect(t, mcpURL, nil)
	calls := e.docs.count(iss + "/oauth/token")
	e.expire(t)
	var wg sync.WaitGroup
	toks := make([]config.Secret, 5)
	for n := range toks {
		wg.Go(func() { toks[n], _ = e.svc.Connector.Source("u1", mcpURL).Token(context.Background()) })
	}

	wg.Wait()
	if e.docs.count(iss+"/oauth/token") != calls+1 || toks[0].Reveal() == "" || slices.ContainsFunc(toks, func(s config.Secret) bool { return s != toks[0] }) {
		t.Fatalf("%d refreshes, tokens %v", e.docs.count(iss+"/oauth/token")-calls, len(slices.Compact(toks)))
	}
}

// testLease checks two Connectors on one database refresh one token once,
// the second reading the first's result; one waits out another's lease;
// and one whose connection goes while it waits needs consent.
func (s *suite) testLease(t T) {
	t.Bubble(func(t T) {
		key := map[string]any{"AppKey": config.NewSecret(crypt.NewKey())}
		a := s.connector(t, key, oauth.Pair(mcpURL, iss))
		b := s.setupOn(t, a.d, connectorFields(key), oauth.Pair(mcpURL, iss))
		a.connect(t, mcpURL, nil)
		ctx := t.Context()
		refreshes := func() int { return a.docs.count(iss+"/oauth/token") + b.docs.count(iss+"/oauth/token") }

		// Both at once: one refresh across both.
		before := refreshes()
		a.expire(t)
		var wg sync.WaitGroup
		var ta, tb config.Secret
		wg.Go(func() { ta, _ = a.svc.Connector.Source("u1", mcpURL).Token(ctx) })
		wg.Go(func() { tb, _ = b.svc.Connector.Source("u1", mcpURL).Token(ctx) })
		wg.Wait()
		if refreshes() != before+1 || ta.Reveal() == "" || ta != tb {
			t.Fatalf("%d refreshes, same token %v", refreshes()-before, ta == tb)
		}

		// A lease another holds: wait it out, then refresh.
		before = refreshes()
		a.expire(t)
		if _, err := db.Exec(ctx, a.d, `UPDATE oauth_tokens SET lease_until = $1`, time.Now().Add(300*time.Millisecond).UTC()); err != nil {
			t.Fatal(err)
		}

		if _, err := b.svc.Connector.Source("u1", mcpURL).Token(ctx); err != nil || refreshes() != before+1 {
			t.Fatalf("Token past a lease = %v, %d refreshes", err, refreshes()-before)
		}

		// Another renews it while one waits on its lease: the waiter takes the
		// renewed token and refreshes nothing.
		before = refreshes()
		a.expire(t)
		if _, err := db.Exec(ctx, a.d, `UPDATE oauth_tokens SET lease_until = $1`, time.Now().Add(time.Minute).UTC()); err != nil {
			t.Fatal(err)
		}

		waited := make(chan error, 1)
		go func() {
			_, err := b.svc.Connector.Source("u1", mcpURL).Token(ctx)
			waited <- err
		}()
		time.Sleep(150 * time.Millisecond)
		if _, err := db.Exec(ctx, a.d, `UPDATE oauth_tokens SET expires_at = $1`, time.Now().Add(time.Hour).UTC()); err != nil {
			t.Fatal(err)
		}

		if err := <-waited; err != nil || refreshes() != before {
			t.Fatalf("Token renewed by another = %v, %d refreshes", err, refreshes()-before)
		}

		// The connection goes while one waits on a lease.
		a.expire(t)
		if _, err := db.Exec(ctx, a.d, `UPDATE oauth_tokens SET lease_until = $1`, time.Now().Add(time.Minute).UTC()); err != nil {
			t.Fatal(err)
		}

		done := make(chan error, 1)
		go func() {
			_, err := b.svc.Connector.Source("u1", mcpURL).Token(ctx)
			done <- err
		}()
		time.Sleep(150 * time.Millisecond)
		if _, err := db.Exec(ctx, a.d, `DELETE FROM oauth_tokens`); err != nil {
			t.Fatal(err)
		}

		if err := <-done; !isConsent(err) {
			t.Fatalf("Token of a connection gone = %v", err)
		}
	})
}

// testNoDocument checks a Connector with no document URL serves no route,
// and needs another way to a client.
func (s *suite) testNoDocument(t T) {
	e := s.connector(t, map[string]any{"OAuthConnectorMetadataURL": ""}, oauth.Pair(mcpURL, iss))
	webtest.New(t, e.router).Get("/oauth-client.json").Status(http.StatusNotFound)
	if err, _ := e.startDirect("u1", oauth.Challenge{Resource: mcpURL}); err == nil || !strings.Contains(err.Error(), "no client") {
		t.Fatalf("Start = %v", err)
	}
}

// testConnectorDBError checks each database error of the Connector fails
// its call.
func (s *suite) testConnectorDBError(t T) {
	var g guard
	testkit.Events(t, g.listener())
	e := s.connector(t, map[string]any{"OAuthConnectorRegistration": true}, oauth.Pair(mcpURL, iss), oauth.Pair("https://api.fake/r", "https://as.fake"))
	as := newFake("as.fake")
	e.docs.host("as.fake", as)
	ctx := t.Context()
	e.connect(t, mcpURL, nil)
	src := e.svc.Connector.Source("u1", mcpURL)
	cb := func() error {
		r := e.user.Get("/connect/start?" + url.Values{"resource": {"https://api.fake/r"}}.Encode())
		if r.Code != http.StatusFound {
			return errors.New(r.Body)
		}

		loc, _ := url.Parse(r.Header.Get("Location"))

		return e.callback(t, loc, url.Values{"code": {"c"}, "iss": {"https://as.fake"}})
	}

	for _, tc := range []struct {
		what, prefix string
		run          func() error
	}{
		{"row", "SELECT owner, resource", func() error { _, err := src.Token(ctx); return err }},
		{"Connections", "SELECT owner, resource", func() error { _, err := e.svc.Connector.Connections(ctx, "u1"); return err }},
		{"Disconnect find", "SELECT owner, resource", func() error { return e.svc.Connector.Disconnect(ctx, "u1", mcpURL) }},
		{"Disconnect", "DELETE FROM oauth_tokens", func() error { return e.svc.Connector.Disconnect(ctx, "u1", mcpURL) }},
		{"Refused", "UPDATE oauth_tokens SET expires_at", func() error {
			s2 := e.svc.Connector.Source("u1", mcpURL)
			tok, _ := s2.Token(ctx)
			return s2.Refused(ctx, tok, &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{"Www-Authenticate": {`Bearer error="invalid_token"`}}})
		}},
		{"lease", "UPDATE oauth_tokens SET lease_until = $3", func() error { e.expire(t); _, err := src.Token(ctx); return err }},
		{"renew read", "SELECT owner, resource", func() error {
			e.expire(t)
			g.set()
			n := 0
			g.setFunc(func(sql string) bool { n++; return strings.HasPrefix(sql, "SELECT owner, resource") && n > 2 })
			_, err := src.Token(ctx)
			g.setFunc(nil)
			return err
		}},
		{"refresh write", "UPDATE oauth_tokens SET scopes", func() error { e.expire(t); _, err := src.Token(ctx); return err }},
		{"registration find", "SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1", func() error { return cb() }},
		{"registration keep", "INSERT INTO oauth_registrations", func() error { return cb() }},
		{"secret", "SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1 AND", func() error { return cb() }},
		{"Finish store", "INSERT INTO oauth_tokens", func() error { return cb() }},
		{"Finish count", "SELECT COUNT(*) FROM oauth_tokens", func() error { return cb() }},
	} {
		g.set(tc.prefix)
		if err := tc.run(); err == nil {
			t.Errorf("%s = nil", tc.what)
		}

		g.set()
	}

	// A refused refresh whose drop fails; a refresh whose secret read
	// fails.
	as.token = nil
	if err := cb(); err != nil {
		t.Fatal(err)
	}

	fsrc := e.svc.Connector.Source("u1", "https://api.fake/r")
	as.token = func(url.Values, *http.Request) (int, map[string]any) {
		return http.StatusBadRequest, map[string]any{"error": "invalid_grant"}
	}
	e.expire(t)
	g.set("DELETE FROM oauth_tokens")
	if _, err := fsrc.Token(ctx); err == nil || isConsent(err) {
		t.Fatalf("refused refresh with a failed drop = %v", err)
	}

	g.set("SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1 AND")
	if _, err := fsrc.Token(ctx); err == nil || isConsent(err) {
		t.Fatalf("refresh with a failed secret read = %v", err)
	}

	g.set()

	// Reading the row while another holds the lease fails.
	as.token = nil
	if err := e.svc.Connector.Disconnect(ctx, "u1", "https://api.fake/r"); err != nil {
		t.Fatal(err)
	}

	if err := cb(); err != nil {
		t.Fatal(err)
	}

	e.expire(t)
	if _, err := db.Exec(ctx, e.d, `UPDATE oauth_tokens SET lease_until = $1`, time.Now().Add(time.Minute).UTC()); err != nil {
		t.Fatal(err)
	}

	reads := 0
	g.setFunc(func(sql string) bool { reads++; return strings.HasPrefix(sql, "SELECT owner, resource") && reads > 2 })
	if _, err := fsrc.Token(ctx); err == nil || isConsent(err) {
		t.Fatalf("waiting read = %v", err)
	}

	g.setFunc(nil)

	// Races another process wins: the row goes between the lease and the
	// read under it, and between Disconnect's find and its delete.
	var hook atomic.Pointer[func(ctx context.Context, sql string)]
	testkit.Events(t, event.Before(func(ctx context.Context, st db.Statement) error {
		if f := hook.Load(); f != nil {
			(*f)(ctx, st.SQL)
		}

		return nil
	}))
	deleteOn := func(prefix string, skip int) {
		n := 0
		f := func(ctx context.Context, sql string) {
			if strings.HasPrefix(sql, prefix) {
				if n++; n > skip {
					hook.Store(nil)
					_, _ = db.Exec(ctx, e.d, `DELETE FROM oauth_tokens`)
				}
			}
		}
		hook.Store(&f)
	}

	if _, err := db.Exec(ctx, e.d, `UPDATE oauth_tokens SET lease_until = NULL`); err != nil {
		t.Fatal(err)
	}

	deleteOn("SELECT owner, resource", 1)
	if _, err := fsrc.Token(ctx); !isConsent(err) {
		t.Fatalf("row gone under the lease = %v", err)
	}

	if err := cb(); err != nil {
		t.Fatal(err)
	}

	deleteOn("DELETE FROM oauth_tokens WHERE owner", 0)
	if err := e.svc.Connector.Disconnect(ctx, "u1", "https://api.fake/r"); err == nil {
		t.Fatal("Disconnect of a row gone meanwhile")
	}
}

// testTabs checks the start cookie waits for several connects: two tabs
// each finish, and the oldest of six is dropped.
func (s *suite) testTabs(t T) {
	e := s.connector(t, nil, oauth.Pair("https://api.fake/r", "https://as.fake"), oauth.Registered("https://as.fake", "conf", config.Secret{}))
	e.docs.host("as.fake", newFake("as.fake"))
	ok := url.Values{"code": {"c"}, "iss": {"https://as.fake"}}

	// Two tabs, finished in either order.
	one, two := e.start(t, "https://api.fake/r", nil), e.start(t, "https://api.fake/r", nil)
	for _, loc := range []*url.URL{two, one} {
		if err := e.callback(t, loc, url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); err != nil {
			t.Fatalf("Finish = %v", err)
		}
	}

	// Six: the first is dropped, the second still finishes.
	locs := make([]*url.URL, 6)
	for n := range locs {
		locs[n] = e.start(t, "https://api.fake/r", nil)
	}

	if err := e.callback(t, locs[0], ok); err == nil {
		t.Fatal("Finish of a dropped connect")
	}

	if err := e.callback(t, locs[1], url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); err != nil {
		t.Fatalf("Finish = %v", err)
	}
}

// testBackoff checks a server whose metadata cannot be fetched costs one
// round a minute, from Start and from refresh alike.
func (s *suite) testBackoff(t T) {
	key := map[string]any{"AppKey": config.NewSecret(crypt.NewKey())}
	e := s.connector(t, key, oauth.Pair("https://api.fake/r", "https://as.fake"), oauth.Registered("https://as.fake", "conf", config.Secret{}))
	as := newFake("as.fake")
	e.docs.host("as.fake", as)
	if err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); err != nil {
		t.Fatal(err)
	}

	// A second process, its cache empty, with the server down.
	down := s.setupOn(t, e.d, connectorFields(key), oauth.Pair("https://api.fake/r", "https://as.fake"), oauth.Registered("https://as.fake", "conf", config.Secret{}))
	down.docs.host("as.fake", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	for range 20 {
		if err, _ := down.startDirect("u1", oauth.Challenge{Resource: "https://api.fake/r"}); err == nil {
			t.Fatal("Start with the server down")
		}
	}

	src := down.svc.Connector.Source("u1", "https://api.fake/r")
	for range 20 {
		e.expire(t)
		if _, err := src.Token(t.Context()); err == nil {
			t.Fatal("refresh with the server down")
		}
	}

	if n := down.docs.total(); n != 2 {
		t.Fatalf("%d fetches for 40 calls", n)
	}
}

// testOneRegistration checks concurrent Starts at one issuer register
// once, and all use that client.
func (s *suite) testOneRegistration(t T) {
	e := s.connector(t, map[string]any{"OAuthConnectorRegistration": true}, oauth.Pair("https://api.fake/r", "https://as.fake"))
	as := newFake("as.fake")
	e.docs.host("as.fake", as)
	// Another process keeps a registration between this one's checks: it
	// is used, and nothing is registered; then that second check fails.
	var hook atomic.Pointer[func(ctx context.Context)]
	testkit.Events(t, event.Before(func(ctx context.Context, st db.Statement) error {
		if f := hook.Load(); f != nil && strings.HasPrefix(st.SQL, "SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1") && !strings.Contains(st.SQL, "AND") {
			(*f)(ctx)
		}

		return nil
	}))
	reads := 0
	other := func(ctx context.Context) {
		if reads++; reads == 2 {
			_, _ = db.Exec(ctx, e.d, `INSERT INTO oauth_registrations (issuer, client_id, created_at) VALUES ('https://as.fake', 'other', $1)`, time.Now().UTC())
		}
	}
	hook.Store(&other)
	if _, loc := e.startDirect("u1", oauth.Challenge{Resource: "https://api.fake/r"}); !strings.Contains(loc, "client_id=other") || as.registrations != 0 {
		t.Fatalf("Location %q after %d registrations", loc, as.registrations)
	}

	hook.Store(nil)
	if _, err := db.Exec(t.Context(), e.d, `DELETE FROM oauth_registrations`); err != nil {
		t.Fatal(err)
	}

	// Each later read of the registration failing in turn: the
	// registration's own check, and the read after it.
	var g guard
	testkit.Events(t, g.listener())
	for _, fail := range []int{2, 3} {
		if _, err := db.Exec(t.Context(), e.d, `DELETE FROM oauth_registrations`); err != nil {
			t.Fatal(err)
		}

		n := 0
		g.setFunc(func(sql string) bool {
			if strings.HasPrefix(sql, "SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1") && !strings.Contains(sql, "AND") {
				n++
				return n == fail
			}

			return false
		})
		if err, _ := e.startDirect("u1", oauth.Challenge{Resource: "https://api.fake/r"}); err == nil {
			t.Fatalf("Start with read %d failing = nil", fail)

		}
	}

	g.setFunc(nil)
	if _, err := db.Exec(t.Context(), e.d, `DELETE FROM oauth_registrations`); err != nil {
		t.Fatal(err)
	}

	as.registrations = 0

	// The registration waits until the others have come.
	gate := make(chan struct{})
	as.register = func() (int, any) {
		<-gate
		as.registrations++
		return http.StatusCreated, map[string]any{"client_id": "dyn"}
	}

	var wg sync.WaitGroup
	locs := make([]string, 3)
	for n := range locs {
		wg.Go(func() { _, locs[n] = e.startDirect("u1", oauth.Challenge{Resource: "https://api.fake/r"}) })
	}

	time.Sleep(200 * time.Millisecond)
	close(gate)
	wg.Wait()
	for _, loc := range locs {
		if !strings.Contains(loc, "client_id=dyn") {
			t.Fatalf("Location %q", loc)
		}
	}

	if as.registrations != 1 {
		t.Fatalf("%d registrations", as.registrations)
	}
}

// testDisconnectRace checks a Disconnect while a refresh runs: the refresh
// leaves no row, revokes what it got, and needs consent.
func (s *suite) testDisconnectRace(t T) {
	e := s.connector(t, nil, oauth.Pair("https://api.fake/r", "https://as.fake"), oauth.Registered("https://as.fake", "conf", config.Secret{}))
	as := newFake("as.fake")
	e.docs.host("as.fake", as)
	if err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); err != nil {
		t.Fatal(err)
	}

	// The Disconnect lands just before the refresh's write.
	ctx := t.Context()
	var armed atomic.Bool
	armed.Store(true)
	testkit.Events(t, event.Before(func(ctx context.Context, st db.Statement) error {
		if strings.HasPrefix(st.SQL, "UPDATE oauth_tokens SET scopes") && armed.CompareAndSwap(true, false) {
			_, _ = db.Exec(ctx, e.d, `DELETE FROM oauth_tokens`)
		}

		return nil
	}))
	e.expire(t)
	if _, err := e.svc.Connector.Source("u1", "https://api.fake/r").Token(ctx); !isConsent(err) {
		t.Fatalf("Token = %v", err)
	}

	if list, _ := e.svc.Connector.Connections(ctx, "u1"); len(list) != 0 {
		t.Fatalf("connections %+v", list)
	}

	if !slices.Contains(as.revoked, "rt1") || !slices.Contains(as.revoked, "at-refresh_token") {
		t.Fatalf("revoked %v", as.revoked)
	}

	// The lease runs out and another takes it before the write: an error,
	// and the row is the other's.
	if err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); err != nil {
		t.Fatal(err)
	}

	var steal atomic.Bool
	steal.Store(true)
	testkit.Events(t, event.Before(func(ctx context.Context, st db.Statement) error {
		if strings.HasPrefix(st.SQL, "UPDATE oauth_tokens SET scopes") && steal.CompareAndSwap(true, false) {
			_, _ = db.Exec(ctx, e.d, `UPDATE oauth_tokens SET lease_until = $1`, time.Now().Add(time.Hour).UTC())
		}

		return nil
	}))
	e.expire(t)
	if _, err := e.svc.Connector.Source("u1", "https://api.fake/r").Token(ctx); err == nil || isConsent(err) {
		t.Fatalf("Token past its lease = %v", err)
	}

	// Another renews it just before this one takes the lease: the renewed
	// token, and no refresh.
	if _, err := db.Exec(ctx, e.d, `UPDATE oauth_tokens SET lease_until = NULL`); err != nil {
		t.Fatal(err)
	}

	var renew atomic.Bool
	renew.Store(true)
	testkit.Events(t, event.Before(func(ctx context.Context, st db.Statement) error {
		if strings.HasPrefix(st.SQL, "UPDATE oauth_tokens SET lease_until = $3") && renew.CompareAndSwap(true, false) {
			_, _ = db.Exec(ctx, e.d, `UPDATE oauth_tokens SET expires_at = $1, updated_at = $2`, time.Now().Add(time.Hour).UTC(), time.Now().UTC())
		}

		return nil
	}))
	e.expire(t)
	calls := as.calls
	if _, err := e.svc.Connector.Source("u1", "https://api.fake/r").Token(ctx); err != nil || as.calls != calls {
		t.Fatalf("Token renewed meanwhile = %v, %d calls", err, as.calls-calls)
	}
}

// testMixUp checks a server that sends no iss cannot take another
// server's code: an unpaired issuer gets its own callback and client
// document, and a code that arrives on another issuer's callback is never
// redeemed (RFC 9700, section 4.4). Paired issuers keep the configured
// callback and document: the app's settings trust them.
func (s *suite) testMixUp(t T) {
	e := s.connector(t, nil, oauth.Pair("https://api.honest/r", "https://honest.fake"))
	evil, honest := newFake("evil.fake"), newFake("honest.fake")
	for _, f := range []*fake{evil, honest} {
		f.set("authorization_response_iss_parameter_supported", nil)
		f.set("client_id_metadata_document_supported", true)
		e.docs.host(f.host, f)
	}

	// The paired honest server with no Registered client, which sends iss:
	// its own callback and document, as an unpaired one gets.
	honest.set("authorization_response_iss_parameter_supported", true)
	hloc := e.start(t, "https://api.honest/r", nil)
	if hloc.Query().Get("redirect_uri") != connectCB+"/"+segment("https://honest.fake") || hloc.Query().Get("client_id") != clientDoc+"/"+segment("https://honest.fake") {
		t.Fatalf("paired Location %v", hloc)
	}

	// The unpaired evil server, confirmed by the user, which says it sends
	// iss: its own callback and document.
	evil.set("authorization_response_iss_parameter_supported", true)
	evil.prmAtRoot = true
	loc := e.start(t, "https://evil.fake/api", url.Values{"issuer": {"https://evil.fake"}})
	cb, doc := loc.Query().Get("redirect_uri"), loc.Query().Get("client_id")
	if !strings.HasPrefix(cb, connectCB+"/") || !strings.HasPrefix(doc, clientDoc+"/") || strings.TrimPrefix(cb, connectCB) != strings.TrimPrefix(doc, clientDoc) {
		t.Fatalf("unpaired Location %v", loc)
	}

	// The issuer's document lists only its callback; nothing is served at
	// the configured URL itself, which would list the shared callback.
	webtest.New(t, e.router).Get(pathOf(t, clientDoc)).Status(http.StatusNotFound)
	for id, want := range map[string]string{doc: cb} {
		var d struct {
			ClientID     string   `json:"client_id"`
			RedirectURIs []string `json:"redirect_uris"`
		}
		webtest.New(t, e.router).Get(pathOf(t, id)).Status(http.StatusOK).JSON(&d)
		if d.ClientID != id || !slices.Equal(d.RedirectURIs, []string{want}) {
			t.Fatalf("document %s = %+v", id, d)
		}
	}

	webtest.New(t, e.router).Get("/oauth-client.json/bad").Status(http.StatusNotFound)
	webtest.New(t, e.router).Get("/oauth-client.json/" + strings.Repeat("~", 12)).Status(http.StatusNotFound)

	// The evil server sends the browser to the honest one, which answers on
	// the honest callback, or on the evil one, with its code and no iss:
	// refused, nothing sent to evil.
	calls := evil.calls
	q := url.Values{"code": {"code-issued-by-honest"}, "state": {loc.Query().Get("state")}}
	e.user.Get("/connect/cb?" + q.Encode()).Status(http.StatusOK)
	if !errors.Is(e.finished, oauth.ErrIssuer) || evil.calls != calls {
		t.Fatalf("Finish = %v, %d evil token calls", e.finished, evil.calls-calls)
	}

	loc = e.start(t, "https://evil.fake/api", url.Values{"issuer": {"https://evil.fake"}})
	evil.set("authorization_response_iss_parameter_supported", nil)
	if err := e.callback(t, loc, url.Values{"code": {"code-issued-by-honest"}}); !errors.Is(err, oauth.ErrIssuer) || evil.calls != calls {
		t.Fatalf("Finish with no iss = %v, %d evil token calls", err, evil.calls-calls)
	}

	// On its own callback, with its iss, the evil flow still works.
	if err := e.callback(t, e.start(t, "https://evil.fake/api", url.Values{"issuer": {"https://evil.fake"}}), url.Values{"code": {"c"}, "iss": {"https://evil.fake"}}); err != nil {
		t.Fatalf("Finish on its own callback = %v", err)
	}
}

// testMixUp2 checks the case where a server that does not send iss would
// use this app's document for itself to send a user to an honest server:
// an unpaired server that does not send iss gets no document client, and
// a document is served only for an issuer a Start marked, in any process
// on the database.
func (s *suite) testMixUp2(t T) {
	key := map[string]any{"AppKey": config.NewSecret(crypt.NewKey())}
	e := s.connector(t, key, oauth.Pair("https://api.honest/r", "https://honest.fake"))
	other := s.setupOn(t, e.d, connectorFields(key), oauth.Pair("https://api.honest/r", "https://honest.fake"))
	evil, honest := newFake("evil.fake"), newFake("honest.fake")
	for _, f := range []*fake{evil, honest} {
		f.set("authorization_response_iss_parameter_supported", nil)
		f.set("client_id_metadata_document_supported", true)
		e.docs.host(f.host, f)
	}

	// No iss, no registration: the evil server is refused, and its
	// document is not served.
	evil.prmAtRoot = true
	err, _ := e.startDirect("u1", oauth.Challenge{Resource: "https://evil.fake/api", Issuer: "https://evil.fake"})
	if err == nil || !strings.Contains(err.Error(), "no client") {
		t.Fatalf("Start = %v", err)
	}

	seg := "/oauth-client.json/" + segment("https://evil.fake")
	webtest.New(t, e.router).Get(seg).Status(http.StatusNotFound)

	// It says it sends iss: the document client, its mark kept, so the
	// other process serves the document too.
	evil.set("authorization_response_iss_parameter_supported", true)
	e2 := s.setupOn(t, e.d, connectorFields(key), oauth.Pair("https://api.honest/r", "https://honest.fake"))
	e2.docs.host("evil.fake", evil)
	loc := e2.start(t, "https://evil.fake/api", url.Values{"issuer": {"https://evil.fake"}})
	if !strings.HasSuffix(loc.Query().Get("client_id"), seg) {
		t.Fatalf("Location %v", loc)
	}

	webtest.New(t, other.router).Get(seg).Status(http.StatusOK)

	// The database failing: the document route, the registration read and
	// the mark's write each fail.
	var g guard
	testkit.Events(t, g.listener())
	g.set("SELECT issuer FROM oauth_registrations")
	webtest.New(t, other.router).Get(seg).Status(http.StatusInternalServerError)
	g.set("SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1")
	other.docs.host("evil.fake", evil)
	if err, _ := other.startDirect("u2", oauth.Challenge{Resource: "https://evil.fake/api", Issuer: "https://evil.fake"}); err == nil {
		t.Error("Start with the registration read failing = nil")
	}

	// A new issuer whose mark cannot be written.
	evil3 := newFake("evil3.fake")
	evil3.set("client_id_metadata_document_supported", true)
	evil3.prmAtRoot = true
	other.docs.host("evil3.fake", evil3)
	g.set("INSERT INTO oauth_registrations (issuer, client_id, created_at)")
	if err, _ := other.startDirect("u2", oauth.Challenge{Resource: "https://evil3.fake/api", Issuer: "https://evil3.fake"}); err == nil {
		t.Error("Start with the mark write failing = nil")
	}

	g.set()

	// It stops sending iss: kept on its document, it is refused, never
	// moved to a registration on the same callback.
	evil.set("authorization_response_iss_parameter_supported", nil)
	fresh := s.setupOn(t, e.d, connectorFields(map[string]any{"AppKey": key["AppKey"], "OAuthConnectorRegistration": true}), oauth.Pair("https://api.honest/r", "https://honest.fake"))
	fresh.docs.host("evil.fake", evil)
	if err, _ := fresh.startDirect("u2", oauth.Challenge{Resource: "https://evil.fake/api", Issuer: "https://evil.fake"}); err == nil || evil.registrations != 0 {
		t.Fatalf("Start after a downgrade = %v, %d registrations", err, evil.registrations)
	}

	// The per-issuer document is never cached.
	if r := webtest.New(t, other.router).Get(seg).Status(http.StatusOK); r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control %q", r.Header.Get("Cache-Control"))
	}

	// The honest server answers on the evil callback, with no iss: refused,
	// nothing sent to evil.
	calls := evil.calls
	if err := e2.callback(t, loc, url.Values{"code": {"code-issued-by-honest"}}); !errors.Is(err, oauth.ErrIssuer) || evil.calls != calls {
		t.Fatalf("Finish = %v, %d evil token calls", err, evil.calls-calls)
	}
}

// segment returns an issuer's path segment, as the Connector makes it.
func segment(issuer string) string {
	sum := sha256.Sum256([]byte(issuer))

	return base64.RawURLEncoding.EncodeToString(sum[:9])
}

// testBounds checks what a server controls is bounded: scopes, token
// lives, and an owner's connections.
func (s *suite) testBounds(t T) {
	e := s.connector(t, nil, oauth.Pair("https://api.fake/r", "https://as.fake"), oauth.Registered("https://as.fake", "conf", config.Secret{}))
	as := newFake("as.fake")
	e.docs.host("as.fake", as)
	ctx := t.Context()

	// Invalid scopes are dropped; more than 32 refused.
	if loc := e.start(t, "https://api.fake/r", url.Values{"scope": {`a a "b c`}}); loc.Query().Get("scope") != "a c" {
		t.Fatalf("scope %q", loc.Query().Get("scope"))
	}

	many := make([]string, 33)
	for n := range many {
		many[n] = "s" + string(rune('a'+n%26)) + string(rune('a'+n/26))
	}

	if err, _ := e.startDirect("u1", oauth.Challenge{Resource: "https://api.fake/r", Scopes: many}); err == nil {
		t.Fatal("Start with 33 scopes")
	}

	// A life of 5s is a minute, and is not refreshed until it ends.
	as.token = func(url.Values, *http.Request) (int, map[string]any) {
		return http.StatusOK, map[string]any{"access_token": "short", "token_type": "Bearer", "expires_in": 5, "refresh_token": "rt"}
	}
	if err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); err != nil {
		t.Fatal(err)
	}

	if d := time.Until(e.conn.Expires); d < 50*time.Second || d > time.Minute {
		t.Fatalf("life %v", d)
	}

	src := e.svc.Connector.Source("u1", "https://api.fake/r")
	calls := as.calls
	for range 3 {
		if tok, err := src.Token(ctx); err != nil || tok.Reveal() != "short" {
			t.Fatalf("Token = %q, %v", tok, err)
		}
	}

	if _, err := db.Exec(ctx, e.d, `UPDATE oauth_tokens SET expires_at = $1`, time.Now().Add(-time.Second).UTC()); err != nil {
		t.Fatal(err)
	}

	if _, err := src.Token(ctx); err != nil || as.calls != calls+1 {
		t.Fatalf("Token at its end = %v, %d calls", err, as.calls-calls)
	}

	// A life of years is 30 days.
	as.token = func(url.Values, *http.Request) (int, map[string]any) {
		return http.StatusOK, map[string]any{"access_token": "long", "token_type": "Bearer", "expires_in": 999999999}
	}
	if err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); err != nil {
		t.Fatal(err)
	}

	if d := time.Until(e.conn.Expires); d > 30*24*time.Hour {
		t.Fatalf("life %v", d)
	}

	// An owner with 100 connections cannot make another, but can renew one.
	if _, err := db.Exec(ctx, e.d, `INSERT INTO oauth_tokens (owner, resource, issuer, client_id, scopes, access, expires_at) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 99) SELECT 'u1', 'https://x.test/' || i, 'i', 'c', '[]', 'a', $1 FROM n`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	if err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); err != nil {
		t.Fatalf("Finish renewing one = %v", err)
	}

	if _, err := db.Exec(ctx, e.d, `INSERT INTO oauth_tokens (owner, resource, issuer, client_id, scopes, access, expires_at) VALUES ('u1', 'https://x.test/100', 'i', 'c', '[]', 'a', $1)`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(ctx, e.d, `DELETE FROM oauth_tokens WHERE resource = 'https://api.fake/r'`); err != nil {
		t.Fatal(err)
	}

	if err := e.callback(t, e.start(t, "https://api.fake/r", nil), url.Values{"code": {"c"}, "iss": {"https://as.fake"}}); err == nil {
		t.Fatal("Finish past 100 connections")
	}
}

// testForgedMark checks a registration answer cannot forge a document
// mark: a client_id at or below this app's document URL is refused, and
// no document is served for it; and a mark kept meanwhile by another
// process leaves no client, not a loop.
func (s *suite) testForgedMark(t T) {
	e := s.connector(t, map[string]any{"OAuthConnectorRegistration": true})
	evil := newFake("evil.fake")
	evil.prmAtRoot = true
	e.docs.host("evil.fake", evil)
	victim := clientDoc + "/" + segment("https://victim.test")
	for _, id := range []string{victim, clientDoc} {
		evil.register = func() (int, any) { return http.StatusCreated, map[string]any{"client_id": id} }
		if err, _ := e.startDirect("u1", oauth.Challenge{Resource: "https://evil.fake/api", Issuer: "https://evil.fake"}); err == nil {
			t.Fatalf("Start with a registration naming %s = nil", id)
		}
	}

	webtest.New(t, e.router).Get(pathOf(t, victim)).Status(http.StatusNotFound)

	// A mark another process keeps between this one's checks: no client.
	evil.register = func() (int, any) { return http.StatusCreated, map[string]any{"client_id": "dyn"} }
	var once atomic.Bool
	once.Store(true)
	testkit.Events(t, event.Before(func(ctx context.Context, st db.Statement) error {
		if strings.HasPrefix(st.SQL, "INSERT INTO oauth_registrations (issuer, client_id, secret") && once.CompareAndSwap(true, false) {
			_, _ = db.Exec(ctx, e.d, `INSERT INTO oauth_registrations (issuer, client_id, created_at) VALUES ('https://evil.fake', $1, $2)`, clientDoc+"/"+segment("https://evil.fake"), time.Now().UTC())
		}

		return nil
	}))
	if err, _ := e.startDirect("u1", oauth.Challenge{Resource: "https://evil.fake/api", Issuer: "https://evil.fake"}); err == nil || !strings.Contains(err.Error(), "no client") {
		t.Fatalf("Start with a mark kept meanwhile = %v", err)
	}

	// A row whose issuer does not hash to the segment serves nothing.
	if _, err := db.Exec(t.Context(), e.d, `INSERT INTO oauth_registrations (issuer, client_id, created_at) VALUES ('https://other.test', $1, $2)`, victim, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	webtest.New(t, e.router).Get(pathOf(t, victim)).Status(http.StatusNotFound)
}

// testSecMixUp checks vk-sec's case with both servers paired, neither
// sending iss, both taking metadata documents: the hostile one gets no
// document client, so it cannot be sent the honest server's code; and once
// it says it sends iss, a code without one is refused.
func (s *suite) testSecMixUp(t T) {
	e := s.connector(t, nil, oauth.Pair("https://evil.fake/r", "https://evil.fake"), oauth.Pair("https://api.honest/r", "https://honest.fake"))
	evil, honest := newFake("evil.fake"), newFake("honest.fake")
	for _, f := range []*fake{evil, honest} {
		f.set("authorization_response_iss_parameter_supported", nil)
		f.set("client_id_metadata_document_supported", true)
		e.docs.host(f.host, f)
	}

	// Neither sends iss: neither gets a document client.
	for _, res := range []string{"https://api.honest/r", "https://evil.fake/r"} {
		if err, _ := e.startDirect("u1", oauth.Challenge{Resource: res}); err == nil || !strings.Contains(err.Error(), "no client") {
			t.Fatalf("Start %s = %v", res, err)
		}
	}

	// The hostile one says it sends iss: its own callback and document,
	// and the honest code, which comes with no iss, is refused there.
	other := s.connector(t, nil, oauth.Pair("https://evil.fake/r", "https://evil.fake"), oauth.Pair("https://api.honest/r", "https://honest.fake"))
	evil.set("authorization_response_iss_parameter_supported", true)
	other.docs.host("evil.fake", evil)
	loc := other.start(t, "https://evil.fake/r", nil)
	calls := evil.calls
	if err := other.callback(t, loc, url.Values{"code": {"code-issued-by-honest"}}); !errors.Is(err, oauth.ErrIssuer) || evil.calls != calls {
		t.Fatalf("Finish = %v, %d evil token calls", err, evil.calls-calls)
	}
}
