package oauth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/token"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/jose"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/ratelimit/memory"
	"go.vel.build/velocity/webtest"
)

// The URLs the tests use.
const (
	home    = "https://as.test"
	fed     = "https://fed.test/tenant"
	resURL  = "https://api.test/mcp"
	prmURL  = "https://api.test/.well-known/oauth-protected-resource/mcp"
	prmPath = "/.well-known/oauth-protected-resource/mcp"
)

// server is an in-memory host for authorization servers: it answers each
// URL with the body set for it, 404 for any other, and counts the hits.
type server struct {
	mu     sync.Mutex
	bodies map[string]string
	hits   map[string]int
	// status, when not 0, answers every request.
	status int
	// gate, when not nil, holds each key set request until it closes.
	gate chan struct{}
}

// newServer returns a server with no bodies.
func newServer() *server { return &server{bodies: map[string]string{}, hits: map[string]int{}} }

// key returns the map key of an https URL: its host and path.
func key(u string) string { return strings.TrimPrefix(u, "https://") }

// set answers u with body.
func (s *server) set(u, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.bodies[key(u)] = body
}

// count returns the hits of u.
func (s *server) count(u string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.hits[key(u)]
}

// total returns every hit.
func (s *server) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := 0
	for _, v := range s.hits {
		n += v
	}

	return n
}

// fail answers every request with status; 0 stops.
func (s *server) fail(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.status = status
}

// hold holds each key set request until gate closes.
func (s *server) hold(gate chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.gate = gate
}

// ServeHTTP answers r.
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	gate := s.gate
	s.mu.Unlock()
	if gate != nil && strings.HasSuffix(r.URL.Path, "/jwks") {
		<-gate
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	k := r.Host + r.URL.Path
	s.hits[k]++
	body, ok := s.bodies[k]
	switch {
	case strings.HasPrefix(body, "redirect:"):
		http.Redirect(w, r, strings.TrimPrefix(body, "redirect:"), http.StatusFound)
	case s.status != 0:
		w.WriteHeader(s.status)
	case !ok:
		w.WriteHeader(http.StatusNotFound)
	default:
		io.WriteString(w, body)
	}
}

// issuer serves iss's metadata at meta, naming its key set at iss/jwks,
// and the key set of keys.
func (s *server) issuer(iss, meta string, keys ...testKey) {
	s.set(meta, `{"issuer":"`+iss+`","authorization_endpoint":"`+iss+`/a","token_endpoint":"`+iss+`/t","jwks_uri":"`+iss+`/jwks","response_types_supported":["code"]}`)
	s.set(iss+"/jwks", jwks(keys...))
}

// testKey is a signing key and its JWK.
type testKey struct {
	signer crypto.Signer
	kid    string
	jwk    string
}

// b64s encodes b as base64url without padding.
func b64s(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// edKey returns a new Ed25519 key named kid.
func edKey(t testing.TB, kid string) testKey {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return testKey{priv, kid, `{"kty":"OKP","crv":"Ed25519","kid":"` + kid + `","x":"` + b64s(pub) + `"}`}
}

// rsaKey returns a new RSA key of bits named kid.
func rsaKey(t testing.TB, kid string, bits int) testKey {
	priv, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}

	return testKey{priv, kid, `{"kty":"RSA","alg":"RS256","use":"sig","kid":"` + kid + `","n":"` + b64s(priv.N.Bytes()) + `","e":"AQAB"}`}
}

// ecKey returns a new P-256 key named kid.
func ecKey(t testing.TB, kid string) testKey {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	b, _ := priv.PublicKey.Bytes()

	return testKey{priv, kid, `{"kty":"EC","crv":"P-256","kid":"` + kid + `","x":"` + b64s(b[1:33]) + `","y":"` + b64s(b[33:]) + `"}`}
}

// jwks returns the key set of keys.
func jwks(keys ...testKey) string {
	list := make([]string, len(keys))
	for i, k := range keys {
		list[i] = k.jwk
	}

	return `{"keys":[` + strings.Join(list, ",") + `]}`
}

// mint returns an access token of k with typ at+jwt and the usual claims,
// changed by edit.
func mint(t testing.TB, k testKey, edit func(c map[string]any)) string {
	t.Helper()
	c := map[string]any{"iss": home, "sub": "u1", "aud": resURL, "exp": time.Now().Add(10 * time.Minute).Unix(), "client_id": "cli", "scope": "apps:write", "jti": "j1"}
	if edit != nil {
		edit(c)
	}

	typ := "at+jwt"
	if v, ok := c["typ"].(string); ok {
		typ = v
		delete(c, "typ")
	}

	tok, err := jose.Sign(k.signer, k.kid, typ, c)
	if err != nil {
		t.Fatal(err)
	}

	return tok
}

// seen is what the /who route saw.
type seen struct {
	user   string
	caller auth.Caller
	scopes []string
	access Access
}

// env is a Resource on an app, its authorization servers and a client of
// its routes.
type env struct {
	app    *velocity.App
	srv    *server
	res    *Resource
	client *webtest.Client
	// mu guards last, what /who saw last: handlers write it from the
	// goroutines that send requests.
	mu   sync.Mutex
	last seen
}

// baseFields are the Resource settings every env starts from.
func baseFields() map[string]any {
	return map[string]any{"RateLimitDriver": "memory", "OAuthResourceURL": resURL, "OAuthResourceIssuer": home, "OAuthResourceScopes": []string{"apps:read", "apps:write"}, "OAuthResourceName": "Apps"}
}

// setup opens a Resource with fields over baseFields and opts, on an
// in-memory server, with the metadata mounted and /who behind it.
func setup(t *testing.T, fields map[string]any, opts ...Option) *env {
	t.Helper()

	// Build the app on an in-memory client.
	app := apptest.New(t, nil, baseFields(), fields)
	srv := newServer()
	c, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, srv)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })
	app.HTTPClient = c

	// Open the Resource.
	svc, err := Open(t.Context(), app, opts...)
	if err != nil {
		t.Fatal(err)
	}

	// Serve the metadata and a route that records who called.
	e := &env{app: app, srv: srv, res: svc.Resource}
	router := testkit.Router(t)
	svc.Resource.Mount(router)
	router.Handle("GET /who", func(w http.ResponseWriter, r *http.Request) error {
		user, _ := auth.User(r)
		scopes, _ := auth.Scopes(r)
		a, _ := auth.Detail(r).(Access)
		e.mu.Lock()
		e.last = seen{user, auth.CallerOf(r), scopes, a}
		e.mu.Unlock()

		return nil
	}, auth.Middleware(svc.Resource), auth.Required)
	e.client = webtest.New(t, router)

	return e
}

// who sends GET /who with token and returns its answer.
func (e *env) who(token string) *webtest.Response { return e.client.Bearer(token).Get("/who") }

// TestDefaultConfig checks every default.
func TestDefaultConfig(t *testing.T) {
	want := Config{ResourceKeysTTL: time.Hour, IssuerAccessTTL: 15 * time.Minute, IssuerRefreshTTL: 30 * 24 * time.Hour, IssuerRefreshGrace: 30 * time.Second, IssuerCodeTTL: time.Minute, IssuerConsentTTL: 10 * time.Minute, ConnectorRefresh: time.Minute}
	if got := DefaultConfig(); !equalConfig(got, want) {
		t.Fatalf("DefaultConfig = %+v", got)
	}
}

// equalConfig compares the fields DefaultConfig sets.
func equalConfig(a, b Config) bool {
	return a.ResourceKeysTTL == b.ResourceKeysTTL && a.IssuerAccessTTL == b.IssuerAccessTTL && a.IssuerRefreshTTL == b.IssuerRefreshTTL && a.IssuerRefreshGrace == b.IssuerRefreshGrace &&
		a.IssuerCodeTTL == b.IssuerCodeTTL && a.IssuerConsentTTL == b.IssuerConsentTTL && a.ConnectorRefresh == b.ConnectorRefresh && a.ResourceURL == "" && a.IssuerURL == "" && a.ConnectorRedirectURL == ""
}

// wantErr fails t unless err holds each of wants.
func wantErr(t *testing.T, what string, err error, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if err == nil || !strings.Contains(err.Error(), w) {
			t.Errorf("%s = %v, want %q", what, err, w)
		}
	}
}

// TestOpen checks Open names each bad setting as its OAuth field, refuses
// the roles not built yet, and needs some role on.
func TestOpen(t *testing.T) {
	// No app and no role.
	_, err := Open(t.Context(), nil)
	wantErr(t, "Open(nil)", err, "nil app", "no role is on")

	_, err = Open(t.Context(), apptest.New(t, nil))
	wantErr(t, "Open with no fields", err, "no role is on")

	// Each bad Connector setting and option is named; it needs the
	// database, the key and the limits.
	_, err = Open(t.Context(), apptest.New(t, nil, map[string]any{"OAuthConnectorRedirectURL": "http://app.test/cb", "OAuthConnectorMetadataURL": "https://app.test", "OAuthConnectorName": "a\x01", "OAuthConnectorRefresh": time.Duration(0)}),
		Pair("http://api.test", home), Registered("https://other.test", "id", config.Secret{}), Registered(home, "", config.Secret{}))
	wantErr(t, "Open with bad Connector settings", err, "field OAuthConnectorRedirectURL", "field OAuthConnectorMetadataURL", "field OAuthConnectorName", "field OAuthConnectorRefresh",
		`Pair "http://api.test"`, `Registered at "https://other.test"`, `Registered at "https://as.test"`, "the app's database", "app.Keys", "field RateLimitDriver")
	if _, ok := errors.AsType[*config.SettingError](err); !ok {
		t.Errorf("Open = %v, want a SettingError", err)
	}

	// Each bad Resource setting is named.
	bad := map[string]any{"OAuthResourceURL": "http://api.test/mcp", "OAuthResourceIssuer": "", "OAuthResourceScopes": []string{"a", "a"}, "OAuthResourceName": "x\n", "OAuthResourceKeysTTL": time.Duration(0)}
	_, err = Open(t.Context(), apptest.New(t, nil, bad))
	wantErr(t, "Open with bad settings", err, "field OAuthResourceURL", "field OAuthResourceIssuer", "field OAuthResourceScopes", "field OAuthResourceName", "field OAuthResourceKeysTTL")

	// A field of another type is refused.
	if _, err := Open(t.Context(), apptest.New(t, nil, map[string]any{"OAuthResourceURL": 5})); !errors.Is(err, config.ErrDeclaration) {
		t.Errorf("Open with an int OAuthResourceURL = %v", err)
	}

	// The Resource needs the app's client and cache.
	app := apptest.New(t, nil, baseFields())
	app.HTTPClient, app.Cache, app.RateLimits = nil, nil, nil
	_, err = Open(t.Context(), app)
	wantErr(t, "Open with no client, cache or limits", err, "app.HTTPClient", "field CacheDriver", "keeps what it fetches in app.Cache; add CacheDriver to the config, set CACHE_DRIVER and import", "field RateLimitDriver")

	// Federate refuses a bad issuer, a nil mapper, a second mapper and the
	// home issuer.
	m := func(context.Context, Access) (string, error) { return "x", nil }
	_, err = Open(t.Context(), apptest.New(t, nil, baseFields()), Federate("http://fed.test", m), Federate(fed, nil), Federate(fed, m), Federate(fed, m), Federate(home, m))
	wantErr(t, "Open with bad Federate", err, `"http://fed.test" must be an https URL`, "nil Mapper", "twice", "names ResourceIssuer")

	// Implies takes scope tokens only.
	_, err = Open(t.Context(), apptest.New(t, nil, baseFields()), Implies(map[string][]string{"a b": {"c"}}), Implies(map[string][]string{"a": {`c"`}}), Implies(map[string][]string{"": nil}))
	wantErr(t, "Open with bad Implies", err, `Implies "a b"`, `Implies "a"`, `Implies ""`)

	// An unclean path is named as its field.
	_, err = Open(t.Context(), apptest.New(t, nil, baseFields(), map[string]any{"OAuthResourceURL": "https://api.test/v1/../mcp"}))
	wantErr(t, "Open with an unclean path", err, "field OAuthResourceURL")

	// A good Resource opens, and nil options are skipped.
	svc, err := Open(t.Context(), apptest.New(t, nil, baseFields()), nil)
	if err != nil || svc.Resource == nil || svc.Issuer != nil || svc.Connector != nil {
		t.Fatalf("Open = %+v, %v", svc, err)
	}
}

// TestURLRules checks which resource and issuer URLs are taken.
func TestURLRules(t *testing.T) {
	for _, s := range []string{"https://a.test", "https://a.test/mcp", "https://a.test:8443/v1/mcp-x_y.z~"} {
		if _, ok := canonicalURL(s); !ok {
			t.Errorf("canonicalURL(%q) = false", s)
		}
	}

	for _, s := range []string{"", "::", "http://a.test", "https://A.test/x", "https://a.test:443/x", "https://u@a.test", "https://a.test/x?q", "https://a.test/x?", "https://a.test/x#f", "https://a.test/x#", "https://a.test/x/", "https://a.test/", "https://a.test/x%20y", "https://a.test/%7Bid%7D", "https:///x", "https://a.test/v1/../mcp", "https://a.test/a//b", "https://a.test/./mcp", "https://a.test/a/."} {
		if _, ok := canonicalURL(s); ok {
			t.Errorf("canonicalURL(%q) = true", s)
		}
	}

	for _, s := range []string{"https://as.test", "https://as.test/", "https://as.test/t1"} {
		if !issuerURL(s) {
			t.Errorf("issuerURL(%q) = false", s)
		}
	}

	for _, s := range []string{"", "::", "http://as.test", "https://as.test?x", "https://as.test?", "https://as.test#", "https://as.test#f", "https://u@as.test", "https://"} {
		if issuerURL(s) {
			t.Errorf("issuerURL(%q) = true", s)
		}
	}

	for s, want := range map[string]bool{"https://a.test/k": true, "http://a.test/k": false, "https:///k": false, "::": false} {
		if isHTTPS(s) != want {
			t.Errorf("isHTTPS(%q) = %v", s, !want)
		}
	}

	// Scope lists.
	if !validScopes([]string{"a:b", "c"}) || validScopes([]string{""}) || validScopes([]string{"a b"}) || validScopes([]string{`a"`}) || validScopes([]string{strings.Repeat("a", 129)}) || validScopes(make([]string, 33)) {
		t.Error("validScopes")
	}
}

// TestMetadata checks the metadata, its URL with the path inserted, the
// challenge, and the 401s that carry it.
func TestMetadata(t *testing.T) {
	e := setup(t, nil)

	// The metadata names the resource, the home issuer and the scopes.
	md := e.res.Metadata()
	want := ResourceMetadata{Resource: resURL, AuthorizationServers: []string{home}, ScopesSupported: []string{"apps:read", "apps:write"}, BearerMethods: []string{"header"}, ResourceName: "Apps"}
	if !equalMetadata(md, want) {
		t.Fatalf("Metadata = %+v", md)
	}

	md.ScopesSupported[0] = "changed"
	if e.res.Metadata().ScopesSupported[0] != "apps:read" {
		t.Fatal("Metadata shares its scopes")
	}

	// Mount serves it at the path-inserted URL, cached for an hour.
	var got ResourceMetadata
	e.client.Get(prmPath).Status(http.StatusOK).HeaderIs("Cache-Control", "max-age=3600").JSON(&got)
	if !equalMetadata(got, want) {
		t.Fatalf("served %+v", got)
	}

	// The challenge names the metadata and the scopes; a refused token
	// adds invalid_token and keeps them.
	ch := `Bearer resource_metadata="` + prmURL + `", scope="apps:read apps:write"`
	if e.res.Challenge() != ch {
		t.Fatalf("Challenge = %q", e.res.Challenge())
	}

	e.client.Get("/who").Status(http.StatusUnauthorized).HeaderIs("WWW-Authenticate", ch)
	e.who("abc").Status(http.StatusUnauthorized).HeaderIs("WWW-Authenticate", `Bearer error="invalid_token", resource_metadata="`+prmURL+`", scope="apps:read apps:write"`)

	// A resource with no path and no scopes.
	bare := setup(t, map[string]any{"OAuthResourceURL": "https://api.test", "OAuthResourceScopes": []string(nil)})
	if bare.res.Challenge() != `Bearer resource_metadata="https://api.test/.well-known/oauth-protected-resource"` {
		t.Fatalf("Challenge = %q", bare.res.Challenge())
	}

	bare.client.Get("/.well-known/oauth-protected-resource").Status(http.StatusOK)
}

// TestSpecHeaders checks the challenge and the 401 and 403 headers against
// the examples of the MCP 2026-07-28 authorization page and RFC 9728,
// section 5.1, their folded lines joined, and the metadata JSON against
// RFC 9728's field rules.
func TestSpecHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// RFC 9728, section 5.1: a resource with no scopes.
		rfc := setup(t, map[string]any{"OAuthResourceURL": "https://resource.example.com", "OAuthResourceScopes": []string(nil), "OAuthResourceName": ""})
		if got := rfc.res.Challenge(); got != `Bearer resource_metadata="https://resource.example.com/.well-known/oauth-protected-resource"` {
			t.Fatalf("Challenge = %q", got)
		}

		// Its metadata: resource a string, authorization_servers an array,
		// empty members left out.
		var raw map[string]any
		if err := json.Unmarshal([]byte(rfc.client.Get("/.well-known/oauth-protected-resource").Status(http.StatusOK).Body), &raw); err != nil {
			t.Fatal(err)
		}

		servers, ok := raw["authorization_servers"].([]any)
		if raw["resource"] != "https://resource.example.com" || !ok || len(servers) != 1 || servers[0] != home || len(raw) != 3 || raw["bearer_methods_supported"] == nil {
			t.Fatalf("metadata %v", raw)
		}

		// The MCP page: the 401 with scope guidance, and the 403 less its
		// optional error_description.
		e := setup(t, map[string]any{"OAuthResourceURL": "https://mcp.example.com", "OAuthResourceScopes": []string{"files:read"}})
		k := edKey(t, "k1")
		e.srv.issuer(home, home+"/.well-known/oauth-authorization-server", k)
		router := testkit.Router(t)
		router.Handle("GET /write", func(w http.ResponseWriter, r *http.Request) error { return auth.Need(r.Context(), "files:write") }, auth.Middleware(e.res), auth.Required)
		c := webtest.New(t, router)
		c.Get("/write").Status(http.StatusUnauthorized).HeaderIs("WWW-Authenticate", `Bearer resource_metadata="https://mcp.example.com/.well-known/oauth-protected-resource", scope="files:read"`)
		tok := mint(t, k, func(c map[string]any) { c["aud"], c["scope"] = "https://mcp.example.com", "files:read" })
		c.Bearer(tok).Get("/write").Status(http.StatusForbidden).HeaderIs("WWW-Authenticate", `Bearer error="insufficient_scope", scope="files:write", resource_metadata="https://mcp.example.com/.well-known/oauth-protected-resource"`)
	})
}

// equalMetadata compares two protected resource metadata.
func equalMetadata(a, b ResourceMetadata) bool {
	return a.Resource == b.Resource && slices.Equal(a.AuthorizationServers, b.AuthorizationServers) && slices.Equal(a.ScopesSupported, b.ScopesSupported) && slices.Equal(a.BearerMethods, b.BearerMethods) && a.ResourceName == b.ResourceName
}

// TestIdentify checks the user, caller, detail and scopes of good tokens
// from the home and a federated issuer, and each refusal and its event.
func TestIdentify(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var refused testkit.Got[AccessRefused]
		stop := testkit.Events(t, refused.Listener())

		// The home issuer serves RFC 8414 metadata; the federated one only
		// OpenID metadata with its path inserted.
		mapper := func(_ context.Context, a Access) (string, error) {
			switch a.Subject {
			case "nobody":
				return "", nil
			case "boom":
				return "", errors.New("boom")
			}

			return "fed:" + a.Subject, nil
		}
		e := setup(t, nil, Implies(map[string][]string{"apps:write": {"apps:read"}}), Implies(map[string][]string{"apps:read": {"apps:list", "apps:write"}}), Federate(fed, mapper))
		k, fk := edKey(t, "k1"), edKey(t, "f1")
		e.srv.issuer(home, home+"/.well-known/oauth-authorization-server", k)
		e.srv.issuer(fed, "https://fed.test/.well-known/openid-configuration/tenant", fk)

		// A home token: the subject is the user, the client an agent for
		// them, via oauth with no grant even when it names one.
		e.who(mint(t, k, func(c map[string]any) { c["sid"] = "g1" })).Status(http.StatusOK)
		wantCaller := auth.Caller{Kind: auth.KindAgent, ID: "cli", For: "u1", Via: "oauth"}
		if e.last.user != "u1" || e.last.caller != wantCaller || !slices.Equal(e.last.scopes, []string{"apps:write", "apps:read", "apps:list"}) {
			t.Fatalf("home token: %+v", e.last)
		}

		a := e.last.access
		if a.Issuer != home || a.Subject != "u1" || a.ClientID != "cli" || !slices.Equal(a.Scopes, []string{"apps:write"}) || a.ID != "j1" || a.Grant != "g1" || !a.Expires.Equal(time.Unix(time.Now().Add(10*time.Minute).Unix(), 0)) {
			t.Fatalf("access %+v", a)
		}

		// The same subject at the federated issuer is another user.
		e.who(mint(t, fk, func(c map[string]any) { c["iss"] = fed })).Status(http.StatusOK)
		if e.last.user != "fed:u1" || e.last.caller.For != "fed:u1" || e.last.access.Issuer != fed {
			t.Fatalf("federated token: %+v", e.last)
		}

		// A token with no scope holds none.
		e.who(mint(t, k, func(c map[string]any) { delete(c, "scope") })).Status(http.StatusOK)
		if len(e.last.scopes) != 0 {
			t.Fatalf("no scope: %+v", e.last.scopes)
		}

		// Each refusal is a 401 with its event.
		other := edKey(t, "k1")
		for _, tok := range []string{
			"abc",
			mint(t, k, func(c map[string]any) { c["iss"] = "https://evil.test" }),
			mint(t, other, nil),
			mint(t, k, func(c map[string]any) { c["aud"] = "https://api.test/other" }),
			mint(t, k, func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }),
			mint(t, k, func(c map[string]any) { c["nbf"] = time.Now().Add(time.Minute).Unix() }),
			mint(t, k, func(c map[string]any) { c["typ"] = "JWT" }),
			mint(t, k, func(c map[string]any) { delete(c, "client_id") }),
			mint(t, k, func(c map[string]any) { delete(c, "sub") }),
			mint(t, fk, func(c map[string]any) { c["iss"], c["sub"] = fed, "nobody" }),
			mint(t, fk, func(c map[string]any) { c["iss"], c["sub"] = fed, "boom" }),
		} {
			e.who(tok).Status(http.StatusUnauthorized)
		}

		stop()
		want := []AccessRefused{
			{Issuer: home, Reason: "signature"},
			{Issuer: home, Reason: "audience"},
			{Issuer: home, Reason: "expired"},
			{Issuer: home, Reason: "expired"},
			{Issuer: home, Reason: "malformed"},
			{Issuer: home, Reason: "malformed"},
			{Issuer: home, Reason: "malformed"},
			{Issuer: fed, ClientID: "cli", Reason: "unmapped"},
			{Issuer: fed, ClientID: "cli", Reason: "unmapped"},
		}
		if got := refused.List(); !slices.Equal(got, want) {
			t.Fatalf("refused %+v,\nwant %+v", got, want)
		}

		// Authenticate gives the same user.
		req, _ := http.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+mint(t, k, nil))
		if user, err := e.res.Authenticate(req); user != "u1" || err != nil {
			t.Fatalf("Authenticate = %q, %v", user, err)
		}
	})
}

// TestFirst checks a token that is not the Resource's goes to the next
// driver, as an API key would.
func TestFirst(t *testing.T) {
	e := setup(t, nil)
	router := testkit.Router(t)
	var user string
	router.Handle("GET /", func(w http.ResponseWriter, r *http.Request) error {
		user, _ = auth.User(r)
		return nil
	}, auth.Middleware(auth.First(e.res, token.New(config.NewSecret("svc-secret-0123456789abcdef0123456789abcdef"), "svc"))), auth.Required)
	webtest.New(t, router).Bearer("svc-secret-0123456789abcdef0123456789abcdef").Get("/").Status(http.StatusOK)
	if user != "svc" {
		t.Fatalf("user = %q", user)
	}
}

// TestShape checks a token refused by its shape fetches nothing.
func TestShape(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := setup(t, nil)
		k := edKey(t, "k1")
		e.srv.issuer(home, home+"/.well-known/oauth-authorization-server", k)

		// Not a JWT, an unknown issuer, an alg not allowed, none.
		hs := b64s([]byte(`{"alg":"HS256","typ":"at+jwt"}`)) + "." + b64s([]byte(`{"iss":"`+home+`"}`)) + "." + b64s([]byte("sig"))
		none := b64s([]byte(`{"alg":"none"}`)) + "." + b64s([]byte(`{"iss":"`+home+`"}`)) + "." + b64s([]byte("x"))
		for _, tok := range []string{"abc", "a.b.c", mint(t, k, func(c map[string]any) { c["iss"] = "https://evil.test" }), hs, none} {
			e.who(tok).Status(http.StatusUnauthorized)
		}

		if n := e.srv.total(); n != 0 {
			t.Fatalf("%d fetches", n)
		}
	})
}

// TestLocalVia checks only the in-process Issuer's tokens name their grant
// in Via.
func TestLocalVia(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := setup(t, nil)
		k := edKey(t, "k1")
		pub := k.signer.Public()
		e.res.issuers[home] = &trust{local: true, keys: func(context.Context, string) ([]jose.Key, error) {
			return []jose.Key{{ID: "k1", Alg: jose.EdDSA, Public: pub}}, nil
		}}

		e.who(mint(t, k, func(c map[string]any) { c["sid"] = "g1" })).Status(http.StatusOK)
		if e.last.caller.Via != "oauth:g1" {
			t.Fatalf("Via = %q", e.last.caller.Via)
		}

		e.who(mint(t, k, nil)).Status(http.StatusOK)
		if e.last.caller.Via != "oauth" {
			t.Fatalf("Via = %q", e.last.caller.Via)
		}
	})
}

// TestKeyRefetch checks an unknown kid fetches the keys again at most once
// a minute, that new keys are kept, and that a failed refetch keeps the
// old ones.
func TestKeyRefetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := setup(t, nil)
		k1, k2 := edKey(t, "k1"), edKey(t, "k2")
		e.srv.issuer(home, home+"/.well-known/oauth-authorization-server", k1)
		keys := func() int { return e.srv.count(home + "/jwks") }

		// The first token fetches the keys.
		e.who(mint(t, k1, nil)).Status(http.StatusOK)
		if keys() != 1 {
			t.Fatalf("%d key fetches", keys())
		}

		// An unknown kid inside the minute fetches nothing.
		e.who(mint(t, k2, nil)).Status(http.StatusUnauthorized)
		if keys() != 1 {
			t.Fatalf("%d key fetches inside the minute", keys())
		}

		// After it, one refetch, then none again inside the next minute.
		time.Sleep(time.Minute)
		e.who(mint(t, k2, nil)).Status(http.StatusUnauthorized)
		e.who(mint(t, k2, nil)).Status(http.StatusUnauthorized)
		if keys() != 2 {
			t.Fatalf("%d key fetches after a minute", keys())
		}

		// A new key comes with the next refetch, and is kept.
		e.srv.issuer(home, home+"/.well-known/oauth-authorization-server", k1, k2)
		time.Sleep(time.Minute)
		e.who(mint(t, k2, nil)).Status(http.StatusOK)
		e.who(mint(t, k2, nil)).Status(http.StatusOK)
		if keys() != 3 {
			t.Fatalf("%d key fetches after the new key", keys())
		}

		// A failed refetch keeps the old keys.
		e.srv.fail(http.StatusServiceUnavailable)
		time.Sleep(time.Minute)
		e.who(mint(t, edKey(t, "k3"), nil)).Status(http.StatusUnauthorized)
		e.who(mint(t, k1, nil)).Status(http.StatusOK)

		// A token with no kid is checked with every key.
		e.who(mint(t, testKey{signer: k2.signer}, nil)).Status(http.StatusOK)
	})
}

// TestServerDownBounded checks requests while the authorization server
// fails start one fetch round a minute, not one each, and answer 503.
func TestServerDownBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := setup(t, nil)
		k := edKey(t, "k1")
		e.srv.fail(http.StatusNotFound)
		for range 50 {
			e.who(mint(t, k, nil)).Status(http.StatusServiceUnavailable)
		}

		if n := e.srv.total(); n != 2 {
			t.Fatalf("%d fetches for 50 requests", n)
		}

		// A minute on, one more round, which works.
		e.srv.fail(0)
		e.srv.issuer(home, home+"/.well-known/oauth-authorization-server", k)
		time.Sleep(time.Minute)
		e.who(mint(t, k, nil)).Status(http.StatusOK)
	})
}

// TestRefetchShared checks a caller that leaves at once still refetches
// for an unknown kid, so a real key roll is not held up a minute, and that
// callers that come during a refetch share it.
func TestRefetchShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := setup(t, nil)
		k1, k2, k3 := edKey(t, "k1"), edKey(t, "k2"), edKey(t, "k3")
		meta := home + "/.well-known/oauth-authorization-server"
		e.srv.issuer(home, meta, k1)
		keys := func() int { return e.srv.count(home + "/jwks") }
		e.who(mint(t, k1, nil)).Status(http.StatusOK)

		// The key rolls; a caller that is gone already still fetches it.
		e.srv.issuer(home, meta, k1, k2)
		time.Sleep(time.Minute)
		gone, cancel := context.WithCancel(t.Context())
		cancel()
		req := httptest.NewRequestWithContext(gone, http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+mint(t, k2, nil))
		_, _ = e.res.Identify(req)
		e.who(mint(t, k2, nil)).Status(http.StatusOK)
		if keys() != 2 {
			t.Fatalf("%d key fetches after the roll", keys())
		}

		// Two callers during one held refetch share it; one that leaves
		// while it runs is refused.
		e.srv.issuer(home, meta, k1, k2, k3)
		time.Sleep(time.Minute)
		gate := make(chan struct{})
		e.srv.hold(gate)
		var wg sync.WaitGroup
		codes := make([]int, 2)
		for n := range codes {
			wg.Go(func() { codes[n] = e.client.Bearer(mint(t, k3, nil)).Get("/who").Code })
		}

		synctest.Wait()
		req = httptest.NewRequestWithContext(gone, http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+mint(t, k3, nil))
		if _, err := e.res.Identify(req); !errors.Is(err, auth.ErrNoUser) {
			t.Fatalf("Identify while it runs = %v", err)
		}

		close(gate)
		wg.Wait()
		if codes[0] != http.StatusOK || codes[1] != http.StatusOK || keys() != 3 {
			t.Fatalf("codes %v after %d key fetches", codes, keys())
		}
	})
}

// TestServerDown checks kept keys serve until their TTL, then 503.
func TestServerDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := setup(t, nil)
		k := edKey(t, "k1")
		e.srv.issuer(home, home+"/.well-known/oauth-authorization-server", k)
		e.who(mint(t, k, nil)).Status(http.StatusOK)

		// Down inside the TTL: the kept keys still check.
		e.srv.fail(http.StatusServiceUnavailable)
		time.Sleep(59 * time.Minute)
		e.who(mint(t, k, nil)).Status(http.StatusOK)

		// Past it: 503, not 401.
		time.Sleep(2 * time.Minute)
		if p := e.who(mint(t, k, nil)).Problem(http.StatusServiceUnavailable); p.Class != "unavailable" {
			t.Fatalf("class %q", p.Class)
		}
	})
}

// TestAlgorithms checks RS256 and ES256 tokens pass end to end.
func TestAlgorithms(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := setup(t, nil)
		rk, ek := rsaKey(t, "r1", 2048), ecKey(t, "e1")
		e.srv.issuer(home, home+"/.well-known/oauth-authorization-server", rk, ek)
		e.who(mint(t, rk, nil)).Status(http.StatusOK)
		e.who(mint(t, ek, nil)).Status(http.StatusOK)
	})
}

// testFetcher returns a key fetcher on c with its own limits and no
// cache.
func testFetcher(t *testing.T, c *httpclient.Client) keyFetcher {
	t.Helper()
	store, err := memory.New(100)
	if err != nil {
		t.Fatal(err)
	}

	limit, _ := ratelimit.New(ratelimit.Config{Name: "keys", Rate: keyFetches, Per: time.Minute, Burst: keyFetches}, store)

	return keyFetcher{client: c, limit: limit, ttl: time.Hour}
}

// testClient returns an in-memory client on h.
func testClient(t *testing.T, h http.Handler) *httpclient.Client {
	t.Helper()
	c, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, h)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })

	return c
}

// TestDiscover checks the metadata URLs and the order they are tried in,
// and each way a fetch fails.
func TestDiscover(t *testing.T) {
	// The URLs, with the path inserted, then appended.
	if got := serverURLs("https://as.test"); !slices.Equal(got, []string{"https://as.test/.well-known/oauth-authorization-server", "https://as.test/.well-known/openid-configuration"}) {
		t.Fatalf("serverURLs = %q", got)
	}

	if got := serverURLs("https://as.test/t/"); !slices.Equal(got, []string{"https://as.test/.well-known/oauth-authorization-server/t", "https://as.test/.well-known/openid-configuration/t", "https://as.test/t/.well-known/openid-configuration"}) {
		t.Fatalf("serverURLs = %q", got)
	}

	srv := newServer()
	c := testClient(t, srv)
	ctx := t.Context()

	// OpenID Connect with the name inserted, for an issuer with a path.
	srv.set("https://o.test/.well-known/openid-configuration/t", `{"issuer":"https://o.test/t","jwks_uri":"https://o.test/k"}`)
	if md, err := discover(ctx, c, "https://o.test/t"); err != nil || md.JWKSURI != "https://o.test/k" || srv.count("https://o.test/.well-known/oauth-authorization-server/t") != 1 {
		t.Fatalf("discover = %+v, %v", md, err)
	}

	// The last URL answers.
	srv.set("https://a.test/t/.well-known/openid-configuration", `{"issuer":"https://a.test/t","jwks_uri":"https://a.test/k"}`)
	if md, err := discover(ctx, c, "https://a.test/t"); err != nil || md.JWKSURI != "https://a.test/k" {
		t.Fatalf("discover = %+v, %v", md, err)
	}

	// None answers.
	if _, err := discover(ctx, c, "https://none.test"); err == nil || err.Error() != "oauth: fetch answered status 404" {
		t.Fatalf("discover = %v", err)
	}

	// A 5xx stops at once.
	down := newServer()
	down.fail(http.StatusBadGateway)
	if _, err := discover(ctx, testClient(t, down), "https://a.test"); err == nil || down.count("https://a.test/.well-known/openid-configuration") != 0 {
		t.Fatalf("discover = %v, then the next URL", err)
	}

	// Metadata that does not decode, or names another issuer.
	srv.set("https://bad.test/.well-known/oauth-authorization-server", `{"issuer":1}`)
	srv.set("https://mix.test/.well-known/oauth-authorization-server", `{"issuer":"https://other.test"}`)
	if _, err := discover(ctx, c, "https://bad.test"); err == nil || !strings.Contains(err.Error(), "does not decode") {
		t.Fatalf("discover = %v", err)
	}

	if _, err := discover(ctx, c, "https://mix.test"); !errors.Is(err, ErrIssuer) {
		t.Fatalf("discover = %v", err)
	}

	// A call that cannot be sent.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := discover(gone, c, "https://a.test/t"); err == nil {
		t.Fatal("discover with a canceled context")
	}

	// A body past the cap.
	srv.set("https://big.test/.well-known/oauth-authorization-server", strings.Repeat(" ", maxFetch+1))
	if _, err := discover(ctx, c, "https://big.test"); !errors.Is(err, httpclient.ErrTooLarge) {
		t.Fatalf("discover = %v", err)
	}

	// The key set: an http URL, a missing set, one that does not decode.
	for iss, want := range map[string]error{"https://h.test": ErrNotHTTPS, "https://m.test": nil, "https://j.test": errJWKS} {
		jwksURI := iss + "/jwks"
		if want == ErrNotHTTPS {
			jwksURI = "http://h.test/jwks"
		}

		srv.set(iss+"/.well-known/oauth-authorization-server", `{"issuer":"`+iss+`","jwks_uri":"`+jwksURI+`"}`)
		if iss == "https://j.test" {
			srv.set(iss+"/jwks", `{"keys":1}`)
		}

		_, err := testFetcher(t, c).of(iss).fetch(ctx)
		if err == nil || want != nil && !errors.Is(err, want) {
			t.Errorf("fetch %s = %v, want %v", iss, err, want)
		}
	}

	// Past the issuer's rate, across key sets on one limiter, a fetch is
	// refused before it is sent.
	f := testFetcher(t, c)
	for range keyFetches {
		_, _ = f.of("https://rate.test").fetch(ctx)
	}

	before := srv.total()
	if _, err := f.of("https://rate.test").fetch(ctx); !errors.Is(err, errKeyRate) || srv.total() != before {
		t.Fatalf("fetch past the rate = %v", err)
	}

	// A kept key set that does not parse has no keys.
	if ks := testFetcher(t, c).of("https://x.test").parse("junk"); ks != nil {
		t.Fatalf("parse = %v", ks)
	}
}

// TestParseJWKS checks which keys a key set gives.
func TestParseJWKS(t *testing.T) {
	ed, rs, ec := edKey(t, "e"), rsaKey(t, "r", 2048), ecKey(t, "c")
	small := rsaKey(t, "s", 1024)
	n := b64s(rs.signer.(*rsa.PrivateKey).N.Bytes())
	x32 := b64s(make([]byte, 32))
	one := make([]byte, 32)
	one[31] = 1
	for _, tc := range []struct {
		jwk string
		ok  bool
	}{
		{ed.jwk, true},
		{rs.jwk, true},
		{ec.jwk, true},
		{`{"kty":"oct","k":"AA"}`, false},
		{`{"kty":"OKP","crv":"Ed25519","use":"enc","x":"` + x32 + `"}`, false},
		{`{"kty":"RSA","alg":"RS512","n":"` + n + `","e":"AQAB"}`, false},
		{`{"kty":"OKP","crv":"X25519","x":"` + x32 + `"}`, false},
		{`{"kty":"OKP","crv":"Ed25519","x":"!!"}`, false},
		{`{"kty":"OKP","crv":"Ed25519","x":"AAAA"}`, false},
		{`{"kty":"RSA","n":"!!","e":"AQAB"}`, false},
		{`{"kty":"RSA","n":"` + n + `","e":""}`, false},
		{`{"kty":"RSA","n":"` + n + `","e":"AQABAQAB"}`, false},
		{small.jwk, false},
		{`{"kty":"EC","crv":"P-384","x":"` + x32 + `","y":"` + x32 + `"}`, false},
		{`{"kty":"EC","crv":"P-256","x":"AAAA","y":"` + x32 + `"}`, false},
		{`{"kty":"EC","crv":"P-256","x":"` + b64s(one) + `","y":"` + b64s(one) + `"}`, false},
	} {
		keys, err := parseJWKS([]byte(`{"keys":[` + tc.jwk + `]}`))
		if err != nil || (len(keys) == 1) != tc.ok {
			t.Errorf("parseJWKS(%s) = %v, %v", tc.jwk, keys, err)
		}
	}

	if _, err := parseJWKS([]byte("not json")); !errors.Is(err, errJWKS) {
		t.Fatalf("parseJWKS = %v", err)
	}

	// The keys keep their kid and alg.
	keys, _ := parseJWKS([]byte(jwks(ed, rs, ec)))
	if len(keys) != 3 || keys[0].ID != "e" || keys[0].Alg != jose.EdDSA || keys[1].Alg != jose.RS256 || keys[2].Alg != jose.ES256 || keys[1].Public.(*rsa.PublicKey).E != 65537 {
		t.Fatalf("keys %+v", keys)
	}

	if keys[2].Public.(*ecdsa.PublicKey).X.Cmp(new(big.Int).SetBytes(must(ec.signer.(*ecdsa.PrivateKey).PublicKey.Bytes())[1:33])) != 0 {
		t.Fatal("EC key")
	}
}

// must returns v, ignoring err.
func must[T any](v T, _ error) T { return v }

// TestReadChallenge checks the Bearer challenge is found among others and
// its params read.
func TestReadChallenge(t *testing.T) {
	resp := func(values ...string) *http.Response {
		return &http.Response{Header: http.Header{"Www-Authenticate": values}}
	}

	if _, ok := ReadChallenge(resURL, nil); ok {
		t.Fatal("nil response")
	}

	for _, r := range []*http.Response{resp(), resp(`Basic realm="x"`), resp(`Bearer resource_metadata="open`), resp(`realm=x`)} {
		if ch, ok := ReadChallenge(resURL, r); ok {
			t.Errorf("ReadChallenge(%q) = %+v", r.Header, ch)
		}
	}

	for _, tc := range []struct {
		values []string
		want   Challenge
	}{
		{[]string{`Basic realm="a, b", Bearer resource_metadata="` + prmURL + `", scope="a b", error="insufficient_scope"`}, Challenge{Resource: resURL, Metadata: prmURL, Scopes: []string{"a", "b"}, Error: "insufficient_scope"}},
		{[]string{`Basic realm="x"`, `bearer error="invalid_token"`}, Challenge{Resource: resURL, Error: "invalid_token"}},
		{[]string{`Bearer error="invalid_request"`}, Challenge{Resource: resURL}},
		{[]string{`realm=x, Bearer`}, Challenge{Resource: resURL}},
		{[]string{`, Bearer error_description="a \"b, c\"", error="invalid_token" ,`}, Challenge{Resource: resURL, Error: "invalid_token"}},
		{[]string{`Bearer error="bad`, `Bearer scope="x"`}, Challenge{Resource: resURL, Scopes: []string{"x"}}},
	} {
		ch, ok := ReadChallenge(resURL, resp(tc.values...))
		if !ok || ch.Resource != tc.want.Resource || ch.Metadata != tc.want.Metadata || !slices.Equal(ch.Scopes, tc.want.Scopes) || ch.Error != tc.want.Error || ch.Issuer != "" {
			t.Errorf("ReadChallenge(%q) = %+v, %v", tc.values, ch, ok)
		}
	}
}

// TestErrorsAndStatic checks the client side's error texts, Static, and
// that Pair and Registered are kept.
func TestErrorsAndStatic(t *testing.T) {
	// The errors name what they are about.
	if s := (&IssuerUnconfirmed{Resource: resURL, Issuer: home}).Error(); !strings.Contains(s, resURL) || !strings.Contains(s, home) {
		t.Errorf("IssuerUnconfirmed = %q", s)
	}

	if s := (&ConsentNeeded{Resource: resURL}).Error(); !strings.Contains(s, resURL) {
		t.Errorf("ConsentNeeded = %q", s)
	}

	// Static gives its token, and any refusal needs consent.
	src := Static(resURL, config.NewSecret("key"))
	if tok, err := src.Token(t.Context()); src.Resource() != resURL || tok.Reveal() != "key" || err != nil {
		t.Fatalf("Static = %q, %q, %v", src.Resource(), tok, err)
	}

	resp := &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{"Www-Authenticate": {`Bearer scope="a b"`}}}
	if cn, ok := errors.AsType[*ConsentNeeded](src.Refused(t.Context(), config.NewSecret("key"), resp)); !ok || cn.Resource != resURL || !slices.Equal(cn.Scopes, []string{"a", "b"}) {
		t.Fatalf("Refused = %+v", cn)
	}

	// The server's scopes are kept only as valid, distinct tokens, at most
	// maxScopes.
	many := make([]string, 0, 41)
	for i := range 40 {
		many = append(many, "s"+strconv.Itoa(i))
	}

	resp.Header.Set("Www-Authenticate", `Bearer scope="a a b\\c `+strings.Join(many, " ")+`"`)
	cn, _ := errors.AsType[*ConsentNeeded](src.Refused(t.Context(), config.NewSecret("key"), resp))
	if len(cn.Scopes) != maxScopes || cn.Scopes[0] != "a" || cn.Scopes[1] != "s0" || !slices.Equal(cn.Challenge.Scopes, cn.Scopes) {
		t.Fatalf("Refused scopes = %q", cn.Scopes)
	}

	// Pair and Registered are kept.
	var o options
	Pair(resURL, home)(&o)
	Registered(home, "id", config.NewSecret("secret"))(&o)
	if o.pairs[resURL] != home || o.registered[home] != (registration{"id", config.NewSecret("secret")}) {
		t.Fatalf("options %+v", o)
	}

	if !slices.Equal(union([]string{"a"}, []string{"b", "a"}), []string{"a", "b"}) {
		t.Fatal("union")
	}
}
