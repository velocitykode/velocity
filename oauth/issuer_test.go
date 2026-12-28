package oauth

import (
	"bytes"
	"encoding/base64"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/jose"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/web"
	"go.vel.build/velocity/webtest"
)

// The Issuer's URLs in the tests.
const (
	iss    = "https://app.test"
	mcpURL = "https://app.test/mcp"
	docID  = "https://client.test/oauth/client.json"
	appCB  = "https://client.test/cb"
)

// verifier is the PKCE verifier the tests send.
var verifier = strings.Repeat("v", 43)

// testSeed is an Ed25519 seed as IssuerKeys takes it.
func testSeed(b byte) config.Secret {
	return config.NewSecret(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)))
}

// issuerConfig returns the Issuer settings the tests start from.
func issuerConfig() Config {
	cfg := DefaultConfig()
	cfg.IssuerURL, cfg.IssuerKeys, cfg.IssuerResources, cfg.IssuerScopes = iss, []config.Secret{testSeed(7)}, []string{mcpURL}, []string{"apps:read", "apps:write"}

	return cfg
}

// ienv is an Issuer with no database, mounted on a router, and clients of
// it: user signed in as u1, other as u2, anon as no one.
type ienv struct {
	i                 *Issuer
	srv               *server
	router            *web.Router
	user, other, anon *webtest.Client
	// consent is what the consent page got last.
	consent *Consent
}

// newIEnv builds the Issuer of issuerConfig changed by edit, without its
// tables, on an in-memory server of metadata documents.
func newIEnv(t *testing.T, edit func(*Config)) *ienv {
	t.Helper()

	// Build the Issuer on an app with limits, a key and the server.
	app := apptest.New(t, nil, map[string]any{"RateLimitDriver": "memory"})
	srv := newServer()
	app.HTTPClient, app.Keys = testClient(t, srv), testkit.Keyring(t)
	cfg := issuerConfig()
	if edit != nil {
		edit(&cfg)
	}

	keys, err := issuerKeys(cfg.IssuerKeys)
	if err != nil {
		t.Fatal(err)
	}

	u, _ := url.Parse(cfg.IssuerURL)
	e := &ienv{i: buildIssuer(app, cfg, keys, u.Path), srv: srv, router: testkit.Router(t)}

	// Mount it behind a token driver for each user.
	users := auth.Middleware(signedIn{"u1-secret": "u1", "u2-secret": "u2"})
	e.i.Mount(e.router, func(w http.ResponseWriter, r *http.Request) error {
		e.consent, _ = ConsentOf(r)
		return nil
	}, users, auth.Required)
	e.router.Handle("POST /deny", e.i.Deny, users)
	e.router.Handle("POST /approve", func(w http.ResponseWriter, r *http.Request) error {
		return e.i.Approve(w, r, strings.Fields(r.PostFormValue("grant")))
	}, users)
	e.user = webtest.New(t, e.router).Bearer("u1-secret")
	e.other = webtest.New(t, e.router).Bearer("u2-secret")
	e.anon = webtest.New(t, e.router)

	return e
}

// authPath returns an authorize path, its query changed by edit.
func authPath(edit func(v url.Values)) string {
	v := url.Values{"response_type": {"code"}, "client_id": {docID}, "redirect_uri": {appCB}, "code_challenge": {s256(verifier)}, "code_challenge_method": {"S256"}, "resource": {mcpURL}, "state": {"st1"}, "scope": {"apps:read"}}
	if edit != nil {
		edit(v)
	}

	return "/oauth/authorize?" + v.Encode()
}

// post sends a form to path as c.
func post(c *webtest.Client, path string, form url.Values) *webtest.Response {
	req := httptest.NewRequest(http.MethodPost, "https://example.test"+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	return c.Do(req)
}

// register posts body to the registration endpoint as c.
func register(c *webtest.Client, body string) *webtest.Response {
	req := httptest.NewRequest(http.MethodPost, "https://example.test/oauth/register", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	return c.Do(req)
}

// location returns the query of a redirect's Location.
func location(t *testing.T, r *webtest.Response, prefix string) url.Values {
	t.Helper()
	loc := r.Header.Get("Location")
	rest, ok := strings.CutPrefix(loc, prefix+"?")
	if !ok {
		t.Fatalf("Location %q, want %s?...", loc, prefix)
	}

	v, _ := url.ParseQuery(rest)

	return v
}

// TestIssuerSettings checks Open names each bad Issuer setting as its
// field, and needs the database and the key.
func TestIssuerSettings(t *testing.T) {
	bad := map[string]any{
		"RateLimitDriver": "memory", "OAuthIssuerURL": "http://app.test", "OAuthIssuerKeys": []config.Secret{config.NewSecret("bad")}, "OAuthIssuerResources": []string(nil), "OAuthIssuerScopes": []string{"a", "a"},
		"OAuthIssuerAccessTTL": time.Duration(0), "OAuthIssuerRefreshTTL": time.Duration(0), "OAuthIssuerRefreshGrace": 2 * time.Minute, "OAuthIssuerCodeTTL": 11 * time.Minute, "OAuthIssuerConsentTTL": time.Duration(0),
	}
	_, err := Open(t.Context(), apptest.New(t, nil, bad))
	wantErr(t, "Open with bad Issuer settings", err, "field OAuthIssuerURL", "field OAuthIssuerKeys", "field OAuthIssuerResources", "field OAuthIssuerScopes", "field OAuthIssuerAccessTTL",
		"field OAuthIssuerRefreshTTL", "field OAuthIssuerRefreshGrace", "field OAuthIssuerCodeTTL", "field OAuthIssuerConsentTTL", "the app's database", "app.Keys")

	// A good Issuer still needs the limits.
	_, err = Open(t.Context(), apptest.New(t, nil, apptest.Fields("OAuth", issuerConfig())))
	wantErr(t, "Open with no limits", err, "field RateLimitDriver")

	// Each seed rule.
	for _, seeds := range [][]config.Secret{nil, {config.NewSecret("bad")}, {config.NewSecret("AAAA")}, {config.NewSecret(base64.StdEncoding.EncodeToString(make([]byte, 32)))}, {testSeed(1), testSeed(1)}} {
		if _, err := issuerKeys(seeds); err == nil {
			t.Errorf("issuerKeys(%d seeds) = nil", len(seeds))
		}
	}

	if keys, err := issuerKeys([]config.Secret{testSeed(1), testSeed(2)}); err != nil || len(keys) != 2 || keys[0].kid == keys[1].kid {
		t.Fatalf("issuerKeys = %v, %v", keys, err)
	}
}

// TestIssuerMetadata checks the metadata, with and without registration
// and a path, and the JWKS.
func TestIssuerMetadata(t *testing.T) {
	e := newIEnv(t, nil)
	var md ServerMetadata
	e.anon.Get("/.well-known/oauth-authorization-server").Status(http.StatusOK).HeaderIs("Cache-Control", "max-age=3600").JSON(&md)
	if md.Issuer != iss || md.AuthorizationEndpoint != iss+"/oauth/authorize" || md.TokenEndpoint != iss+"/oauth/token" || md.JWKSURI != iss+"/oauth/jwks" || md.RevocationEndpoint != iss+"/oauth/revoke" ||
		md.RegistrationEndpoint != "" || !slices.Equal(md.CodeChallengeMethods, []string{"S256"}) || !md.IssResponseParameter || !md.ClientIDMetadataDocument || !slices.Equal(md.ScopesSupported, []string{"apps:read", "apps:write"}) {
		t.Fatalf("metadata %+v", md)
	}

	if r := post(e.anon, "/oauth/register", nil); r.Code == http.StatusCreated {
		t.Fatal("register is on")
	}

	// The JWKS holds the key that signs.
	r := e.anon.Get("/oauth/jwks").Status(http.StatusOK)
	keys, err := parseJWKS([]byte(r.Body))
	if err != nil || len(keys) != 1 || keys[0].ID != e.i.keys[0].kid {
		t.Fatalf("jwks %s: %v", r.Body, err)
	}

	tok, _ := jose.Sign(e.i.keys[0].priv, e.i.keys[0].kid, "at+jwt", map[string]any{"iss": iss, "sub": "u1", "aud": mcpURL, "exp": time.Now().Add(time.Minute).Unix(), "client_id": "c"})
	if _, err := jose.Verify(tok, jose.Rules{Keys: func(kid string) ([]jose.Key, error) { return e.i.verifyKeys(t.Context(), kid) }, Issuer: iss, Audience: mcpURL, Types: accessTypes}); err != nil {
		t.Fatalf("verify = %v", err)
	}

	// With registration and a path.
	p := newIEnv(t, func(c *Config) { c.IssuerURL, c.IssuerRegistration = iss+"/auth", true })
	p.anon.Get("/.well-known/oauth-authorization-server/auth").Status(http.StatusOK).JSON(&md)
	if md.RegistrationEndpoint != iss+"/auth/oauth/register" {
		t.Fatalf("metadata %+v", md)
	}

	p.anon.Get("/auth/oauth/jwks").Status(http.StatusOK)

	// A nil consent handler is refused at boot.
	defer func() {
		if recover() == nil {
			t.Error("Mount with a nil consent")
		}
	}()
	e.i.Mount(testkit.Router(t), nil)
}

// TestAuthorizeShape checks each bad query is a 400 page, never a
// redirect, and fetches nothing.
func TestAuthorizeShape(t *testing.T) {
	e := newIEnv(t, nil)
	for _, edit := range []func(v url.Values){
		func(v url.Values) { v["state"] = []string{"a", "b"} },
		func(v url.Values) { v.Set("state", strings.Repeat("s", 1025)) },
		func(v url.Values) { v.Set("response_type", "token") },
		func(v url.Values) { v.Del("client_id") },
		func(v url.Values) { v.Del("redirect_uri") },
		func(v url.Values) { v.Set("code_challenge_method", "plain") },
		func(v url.Values) { v.Set("code_challenge", "short") },
		func(v url.Values) { v.Set("code_challenge", strings.Repeat("!", 43)) },
		func(v url.Values) { v.Del("resource") },
		func(v url.Values) { v.Set("scope", "a a") },
	} {
		r := e.user.Get(authPath(edit)).Status(http.StatusBadRequest).HeaderIs("X-Frame-Options", "DENY").HeaderIs("Content-Type", "text/plain; charset=utf-8")
		if r.Header.Get("Location") != "" {
			t.Errorf("redirect %q", r.Header.Get("Location"))
		}
	}

	if e.srv.total() != 0 {
		t.Fatalf("%d fetches", e.srv.total())
	}

	// No one signed in: the middleware answers, the start cookie is set,
	// and nothing is fetched.
	r := e.anon.Get(authPath(nil)).Status(http.StatusUnauthorized)
	if ck := r.Header.Get("Set-Cookie"); !strings.HasPrefix(ck, startCookie+"=") || !strings.Contains(ck, "Secure") || !strings.Contains(ck, "HttpOnly") || !strings.Contains(ck, "SameSite=Lax") || !strings.Contains(ck, "Max-Age=600") {
		t.Fatalf("cookie %q", ck)
	}

	if e.srv.total() != 0 {
		t.Fatalf("%d fetches before sign-in", e.srv.total())
	}

	// A middleware that lets no one through to the checks is a 401.
	open := newIEnv(t, nil)
	router := testkit.Router(t)
	open.i.Mount(router, func(http.ResponseWriter, *http.Request) error { return nil })
	webtest.New(t, router).Get(authPath(nil)).Status(http.StatusUnauthorized)
}

// signedIn is a test driver of the session's scheme: a Bearer secret
// names its user, and the caller's Via reads session, as the session
// driver's does, whose challenge is Session too.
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

// agents is a driver for callers that are not a session sign-in: an agent
// with an API key, the client of an OAuth token, a user-kind API key with
// restricted scopes, and a bearer token, by X-Agent.
type agents struct{}

// Challenge returns Bearer.
func (agents) Challenge() string { return "Bearer" }

// Authenticate returns the user of Identify.
func (a agents) Authenticate(r *http.Request) (string, error) {
	id, err := a.Identify(r)

	return id.User, err
}

// Identify returns the caller X-Agent names, acting as or for u1.
func (agents) Identify(r *http.Request) (auth.Identity, error) {
	c, ok := map[string]auth.Caller{
		"apikey":  {Kind: auth.KindAgent, ID: "bot", For: "u1", Via: "apikey:KEY"},
		"oauth":   {Kind: auth.KindAgent, ID: "cli", For: "u1", Via: "oauth:g1"},
		"userkey": {Kind: auth.KindUser, ID: "u1", Via: "apikey:KEY2"},
		"bearer":  {Kind: auth.KindUser, ID: "u1", Via: "bearer"},
		"unknown": {Kind: auth.KindUser, ID: "u1", Via: ""},
	}[r.Header.Get("X-Agent")]
	if !ok {
		return auth.Identity{}, auth.ErrNoUser
	}

	return auth.Identity{User: "u1", Caller: c, Scopes: []string{"apps:read"}}, nil
}

// sealedForm returns a consent form for user with nonce, and the start
// cookie that waits for nonce, as the authorize endpoint would make them.
func (e *ienv) sealedForm(user, nonce string, ttl time.Duration) (form string, cookie *http.Cookie) {
	exp := time.Now().Add(ttl).Unix()
	form = e.i.seal(purposeConsent, consentForm{User: user, Nonce: nonce, ClientID: docID, RedirectURI: appCB, Resource: mcpURL, Scopes: []string{"apps:read"}, State: "st1", Challenge: s256(verifier), Expires: exp})
	w := httptest.NewRecorder()
	e.i.setPending(w, []pending{{Nonce: nonce, Expires: exp}})

	return form, w.Result().Cookies()[0]
}

// postForm posts form to path with cookie, as the client c.
func postForm(c *webtest.Client, path, form string, cookie *http.Cookie, more url.Values) *webtest.Response {
	v := url.Values{FormField: {form}}
	maps.Copy(v, more)

	req := httptest.NewRequest(http.MethodPost, "https://example.test"+path, strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}

	return c.Do(req)
}

// TestConsentForm checks Deny, and each way a posted form is refused
// before anything is stored: another scope, tampered, another user, no
// waiting consent, past its time, cross-site, no user.
func TestConsentForm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newIEnv(t, nil)

		// Deny sends access_denied back and uses the consent up.
		form, ck := e.sealedForm("u1", "n1", 10*time.Minute)
		r := postForm(e.user, "/deny", form, ck, nil).Status(http.StatusSeeOther)
		if v := location(t, r, appCB); v.Get("error") != "access_denied" || v.Get("state") != "st1" || v.Get("iss") != iss {
			t.Fatalf("query %v", v)
		}

		if set := r.Header.Get("Set-Cookie"); !strings.Contains(set, "Max-Age=0") {
			t.Fatalf("cookie %q", set)
		}

		// The refusals.
		other, _ := e.sealedForm("u1", "n2", 10*time.Minute)
		postForm(e.user, "/approve", form, ck, url.Values{"grant": {"apps:write"}}).Status(http.StatusUnprocessableEntity)
		postForm(e.user, "/deny", form+"x", ck, nil).Status(http.StatusUnprocessableEntity)
		postForm(e.other, "/deny", form, ck, nil).Status(http.StatusUnprocessableEntity)
		postForm(e.user, "/deny", other, ck, nil).Status(http.StatusUnprocessableEntity)
		postForm(e.user, "/deny", form, nil, nil).Status(http.StatusUnprocessableEntity)
		postForm(e.anon, "/deny", form, ck, nil).Status(http.StatusUnauthorized)
		time.Sleep(10 * time.Minute)
		postForm(e.user, "/deny", form, ck, nil).Status(http.StatusUnprocessableEntity)

		// Outside a router, the cross-origin check is Deny's own.
		req := httptest.NewRequest(http.MethodPost, "https://example.test/deny", nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		if err := e.i.Deny(httptest.NewRecorder(), req); err == nil {
			t.Fatal("Deny of a cross-site post")
		}
	})
}

// TestStartCookie checks the start cookie waits for the last five
// consents, so consents in several tabs each work, and stays far under
// 4 KiB at its longest.
func TestStartCookie(t *testing.T) {
	e := newIEnv(t, nil)
	browser := webtest.New(t, e.router)

	// Six starts before sign-in: the cookie keeps the last five.
	var set string
	for range 6 {
		set = browser.Get(authPath(nil)).Status(http.StatusUnauthorized).Header.Get("Set-Cookie")
	}

	value, _, _ := strings.Cut(strings.TrimPrefix(set, startCookie+"="), ";")
	var p []pending
	if !e.i.unseal(purposeStart, value, &p) || len(p) != maxPending || len(set) >= 4096 {
		t.Fatalf("cookie of %d bytes holds %d", len(set), len(p))
	}

	// Each of two waiting consents can be answered, in either order.
	signed := browser.Bearer("u1-secret")
	for _, k := range []int{3, 4} {
		f := e.i.seal(purposeConsent, consentForm{User: "u1", Nonce: p[k].Nonce, RedirectURI: appCB, Expires: time.Now().Add(time.Minute).Unix()})
		postForm(signed, "/deny", f, nil, nil).Status(http.StatusSeeOther)
	}

	// The oldest, dropped, cannot.
	f := e.i.seal(purposeConsent, consentForm{User: "u1", Nonce: "dropped", RedirectURI: appCB, Expires: time.Now().Add(time.Minute).Unix()})
	postForm(signed, "/deny", f, nil, nil).Status(http.StatusUnprocessableEntity)

	// A broken cookie waits for nothing.
	if got := e.i.pendingOf(httptest.NewRequest(http.MethodGet, "/", nil)); got != nil {
		t.Fatalf("pending %v", got)
	}
}

// TestDelegatedConsent checks only a session sign-in reaches the consent
// page or answers it: agents, OAuth clients, user-kind API keys with
// restricted scopes, bearer tokens and drivers with no scheme are refused.
func TestDelegatedConsent(t *testing.T) {
	e := newIEnv(t, nil)
	router := testkit.Router(t)
	who := auth.Middleware(auth.First(signedIn{"u1-secret": "u1"}, agents{}))
	e.i.Mount(router, func(http.ResponseWriter, *http.Request) error { return nil }, who, auth.Required)
	router.Handle("POST /deny", e.i.Deny, who)
	router.Handle("POST /approve", func(w http.ResponseWriter, r *http.Request) error { return e.i.Approve(w, r, nil) }, who)
	form, ck := e.sealedForm("u1", "n1", time.Minute)
	for _, kind := range []string{"apikey", "oauth", "userkey", "bearer", "unknown"} {
		agent := webtest.New(t, router).Header("X-Agent", kind)
		agent.Get(authPath(nil)).Status(http.StatusForbidden)
		postForm(agent, "/deny", form, ck, nil).Status(http.StatusForbidden)
		postForm(agent, "/approve", form, ck, nil).Status(http.StatusForbidden)
	}

	// The session sign-in still answers.
	postForm(webtest.New(t, router).Bearer("u1-secret"), "/deny", form, ck, nil).Status(http.StatusSeeOther)
}

// TestTokenRefusals checks the token endpoint's answers that need no
// database: the body cap, client authentication and the grant type.
func TestTokenRefusals(t *testing.T) {
	e := newIEnv(t, nil)
	req := httptest.NewRequest(http.MethodPost, "https://example.test/oauth/token", strings.NewReader("a="+strings.Repeat("b", maxForm)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	e.anon.Do(req).Status(http.StatusBadRequest)

	// Basic with a secret in the form too, and Basic naming another
	// client; the refusals that read a client row are the suite's.
	basic := func(form url.Values, id, secret string) *webtest.Response {
		req := httptest.NewRequest(http.MethodPost, "https://example.test/oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
		return e.anon.Do(req)
	}

	basic(url.Values{"client_secret": {"x"}}, docID, "").Status(http.StatusUnauthorized).HeaderIs("WWW-Authenticate", `Basic realm="oauth"`)
	basic(url.Values{"client_id": {"other"}}, docID, "").Status(http.StatusUnauthorized)
	req = httptest.NewRequest(http.MethodPost, "https://example.test/oauth/revoke", strings.NewReader("a="+strings.Repeat("b", maxForm)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	e.anon.Do(req).Status(http.StatusBadRequest)
}

// TestRegisterRefusals checks registration's refusals before any client
// is stored, and its limit.
func TestRegisterRefusals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newIEnv(t, func(c *Config) { c.IssuerRegistration = true })
		for body, want := range map[string]string{
			`{`: "invalid_client_metadata",
			`{"redirect_uris":["https://c.test/cb"],"token_endpoint_auth_method":"private_key_jwt"}`: "invalid_client_metadata",
			`{"redirect_uris":["http://c.test/cb"]}`:                                                 "invalid_redirect_uri",
			`{"redirect_uris":["https://c.test/cb"],"client_name":"a\u0001"}`:                        "invalid_client_metadata",
		} {
			if r := register(e.anon, body).Status(http.StatusBadRequest); !strings.Contains(r.Body, `"`+want+`"`) {
				t.Errorf("register %s = %s, want %s", body, r.Body, want)
			}
		}

		for range registrations - 4 {
			register(e.anon, `{`).Status(http.StatusBadRequest)
		}

		register(e.anon, `{`).Status(http.StatusTooManyRequests)
	})
}

// TestClientRules checks the rules for client specs, redirect URIs, hosts,
// documents and PKCE.
func TestClientRules(t *testing.T) {
	// Specs AddClient refuses before it writes.
	i := newIEnv(t, nil).i
	for _, s := range []ClientSpec{
		{ID: "a b", Name: "n", RedirectURIs: []string{appCB}},
		{ID: strings.Repeat("a", 256), Name: "n", RedirectURIs: []string{appCB}},
		{Name: " ", RedirectURIs: []string{appCB}},
		{Name: strings.Repeat("n", 101), RedirectURIs: []string{appCB}},
		{Name: "n"},
		{Name: "n", RedirectURIs: make([]string, 11)},
	} {
		if _, _, err := i.AddClient(t.Context(), nil, s); err != errClientSpec {
			t.Errorf("AddClient(%+v) = %v", s, err)
		}
	}

	// Redirect URIs.
	for s, want := range map[string]bool{appCB: true, "http://127.0.0.1:1/cb": true, "http://[::1]/cb": true, "http://localhost/cb": true, "http://c.test/cb": false, "https://c.test/cb#f": false, "https://u@c.test/cb": false, "cb": false, "::": false, "https://c.test/" + strings.Repeat("a", 1024): false} {
		if validRedirect(s) != want {
			t.Errorf("validRedirect(%q) = %v", s, !want)
		}
	}

	for _, tc := range []struct {
		uris []string
		got  string
		want bool
	}{
		{[]string{appCB}, appCB, true},
		{[]string{appCB}, appCB + "/x", false},
		{[]string{"https://c.test:1/cb"}, "https://c.test:2/cb", false},
		{[]string{"http://127.0.0.1:1/cb"}, "http://127.0.0.1:2/cb", true},
		{[]string{"http://127.0.0.1:1/cb"}, "http://127.0.0.1:2/other", false},
		{[]string{"http://127.0.0.1:1/cb"}, "http://localhost:2/cb", false},
		{[]string{"http://127.0.0.1:1/cb"}, "http://127.0.0.1:2/cb#f", false},
		{[]string{appCB}, "::", false},
	} {
		if matchRedirect(tc.uris, tc.got) != tc.want {
			t.Errorf("matchRedirect(%v, %q) = %v", tc.uris, tc.got, !tc.want)
		}
	}

	// Hosts a document may come from.
	for h, want := range map[string]bool{"client.test": true, "8.8.8.8": true, "localhost": false, "x.LOCALHOST": false, "10.1.2.3": false, "192.168.0.1": false, "169.254.169.254": false, "::1": false, "::ffff:10.0.0.1": false, "fc00::1": false} {
		if publicHost(h) != want {
			t.Errorf("publicHost(%q) = %v", h, !want)
		}
	}

	// Cache ages.
	for cc, want := range map[string]time.Duration{"": time.Hour, "no-cache": time.Hour, "max-age=5": time.Minute, "public, Max-Age=7200": 2 * time.Hour, "max-age=999999": 24 * time.Hour, "max-age=x": time.Hour} {
		if got := docMaxAge(cc); got != want {
			t.Errorf("docMaxAge(%q) = %v", cc, got)
		}
	}

	// Documents.
	if c, ok := parseDoc("https://c.test/d", []byte(`{"client_id":"https://c.test/d","client_name":"D","logo_uri":"https://c.test/l.png","redirect_uris":["https://c.test/cb"],"token_endpoint_auth_method":"none"}`)); !ok || c.Logo != "https://c.test/l.png" || c.Confidential {
		t.Fatalf("parseDoc = %+v, %v", c, ok)
	}

	if _, ok := parseDoc("https://c.test/d", []byte(`nope`)); ok {
		t.Fatal("parseDoc took junk")
	}

	// PKCE.
	if !pkceOK(verifier, s256(verifier)) || pkceOK(verifier, s256(verifier+"x")) || pkceOK("short", s256("short")) || pkceOK(strings.Repeat("v", 129), s256(strings.Repeat("v", 129))) || pkceOK(strings.Repeat("!", 43), s256(strings.Repeat("!", 43))) {
		t.Fatal("pkceOK")
	}

	if !subset(nil, nil) || !subset([]string{"a"}, []string{"a", "b"}) || subset([]string{"c"}, []string{"a"}) {
		t.Fatal("subset")
	}

	if got, ok := ConsentOf(httptest.NewRequest(http.MethodGet, "/", nil)); got != nil || ok {
		t.Fatal("ConsentOf outside a consent")
	}
}
