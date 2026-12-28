package oauth

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/cache"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/jose"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/web"
)

// The fixed limits of the Issuer.
const (
	// maxParam is the longest authorize parameter, in bytes.
	maxParam = 1 << 10
	// maxDoc is the largest client ID metadata document or registration,
	// in bytes.
	maxDoc = 16 << 10
	// maxForm is the largest token, revoke or consent form, in bytes.
	maxForm = 64 << 10
	// maxRedirects is the most redirect URIs a client has.
	maxRedirects = 10
	// maxName is the longest client name, in bytes.
	maxName = 100
	// maxID is the longest registered client ID, in bytes.
	maxID = 255
	// docFetches is how many uncached metadata documents one signed-in
	// user may make the Issuer fetch a minute.
	docFetches = 10
	// registrations is how many clients one address may register a minute.
	registrations = 10
	// pruneEvery is how often a process prunes.
	pruneEvery = time.Minute
	// minDocAge, maxDocAge and docAge bound and default how long a
	// metadata document is kept.
	minDocAge = time.Minute
	maxDocAge = 24 * time.Hour
	docAge    = time.Hour
	// maxCodeTTL is the longest code life RFC 6749, section 4.1.2, allows.
	maxCodeTTL = 10 * time.Minute
	// docSpace is the cache space of metadata documents.
	docSpace = "oauth.clients"
)

// The names the Issuer sets and reads.
const (
	// startCookie binds a consent form to the browser that started it.
	startCookie = "__Host-oauth"
	// purposeStart and purposeConsent seal the start cookie and the form.
	purposeStart   = "oauth:start"
	purposeConsent = "oauth:consent"
	// purposeRefresh seals the grant ID into each refresh token.
	purposeRefresh = "oauth:refresh"
)

// The errors of the Issuer's methods.
var (
	// errNoGrant is a grant the user does not have.
	errNoGrant = problem.New(problem.NotFound, "oauth: no such grant")
	// errNoClient is a client the Issuer does not know.
	errNoClient = problem.New(problem.NotFound, "oauth: no such client")
	// errClientSpec is a ClientSpec AddClient refuses.
	errClientSpec = problem.New(problem.Invalid, "oauth: a client needs an ID of 1 to 255 visible ASCII characters, a name of 1 to 100 characters with no control character, and 1 to 10 redirect URIs, each https or http on a loopback host, with no fragment")
	// errForm is a consent form that is missing, tampered, expired, for
	// another user or from another browser.
	errForm = problem.New(problem.Invalid, "oauth: the consent form is not valid; start again")
	// errClientGone is Approve for a client removed or evicted since its
	// consent page: nothing is granted.
	errClientGone = problem.New(problem.Invalid, "oauth: the client is gone; nothing was granted")
	// errGranted is Approve granting a scope the client did not ask for.
	errGranted = problem.New(problem.Invalid, "oauth: Approve grants a scope the client did not ask for")
	// errSignIn is the authorize endpoint or a consent answer with no
	// signed-in user: the middleware must find one.
	errSignIn = problem.New(problem.Unauthenticated, "oauth: the authorize endpoint needs a signed-in user")
)

// Issuer is the app's authorization server, on app.DB.
type Issuer struct {
	// url is the issuer identifier, and base its path, "" for none.
	url, base string
	// keys sign, the first, and verify, all; verify are them for jose.
	keys   []issuerKey
	verify []jose.Key
	// resources and scopes are what a token may name and hold.
	resources, scopes []string
	// The lives of tokens, codes and the consent form.
	accessTTL, refreshTTL, grace, codeTTL, consentTTL time.Duration
	// registration turns on RFC 7591.
	registration bool
	// d holds the tables, checked at the server's start; sealer seals the
	// form and the start cookie.
	d      *db.DB
	sealer *crypt.Keyring
	// client fetches metadata documents and docs keeps them; fetches limits
	// a user's uncached fetches, registers an address's registrations.
	client    *httpclient.Client
	docs      *cache.Space
	fetches   *ratelimit.Limiter
	registers *ratelimit.Limiter
	// log takes a failed prune.
	log *log.Logger
	// mu guards pruned, when this process last pruned.
	mu     sync.Mutex
	pruned time.Time
}

// issuerKey is one signing key and its kid.
type issuerKey struct {
	kid  string
	priv ed25519.PrivateKey
}

// newIssuer returns the Issuer of cfg on app, or every setting that is
// wrong. It reads no table and fetches nothing.
func newIssuer(app *velocity.App, cfg Config) (*Issuer, []error) {
	// Check the settings.
	var errs []error
	u, ok := canonicalURL(cfg.IssuerURL)
	if !ok {
		errs = append(errs, config.Invalid("oauth", "IssuerURL", cfg.IssuerURL, "must be a canonical https URL: lower-case host, no default port, user, query, fragment or trailing slash, a path of letters, digits and -._~/"))
	}

	keys, kerr := issuerKeys(cfg.IssuerKeys)
	if kerr != nil {
		errs = append(errs, kerr)
	}

	if len(cfg.IssuerResources) == 0 || slices.ContainsFunc(cfg.IssuerResources, func(s string) bool { _, ok := canonicalURL(s); return !ok }) {
		errs = append(errs, config.Invalid("oauth", "IssuerResources", cfg.IssuerResources, "must be one or more canonical https URLs"))
	}

	if !validScopes(cfg.IssuerScopes) {
		errs = append(errs, config.Invalid("oauth", "IssuerScopes", cfg.IssuerScopes, "must be at most 32 scopes, each 1 to 128 visible ASCII characters other than \" and \\, none twice"))
	}

	for _, d := range []struct {
		field    string
		v        time.Duration
		min, max time.Duration
	}{
		{"IssuerAccessTTL", cfg.IssuerAccessTTL, time.Second, 24 * time.Hour},
		{"IssuerRefreshTTL", cfg.IssuerRefreshTTL, time.Minute, 365 * 24 * time.Hour},
		{"IssuerRefreshGrace", cfg.IssuerRefreshGrace, 0, time.Minute},
		{"IssuerCodeTTL", cfg.IssuerCodeTTL, time.Second, maxCodeTTL},
		{"IssuerConsentTTL", cfg.IssuerConsentTTL, time.Minute, time.Hour},
	} {
		if d.v < d.min || d.v > d.max {
			errs = append(errs, config.Invalid("oauth", d.field, d.v, fmt.Sprintf("must be from %v to %v", d.min, d.max)))
		}
	}

	// It needs the database and the key, and fetches documents.
	if app.DB == nil {
		errs = append(errs, errors.New("oauth: the Issuer needs the app's database: set DB_URL"))
	}

	if app.Keys == nil {
		errs = append(errs, errors.New("oauth: the Issuer seals its consent form with app.Keys: set APP_KEY"))
	}

	errs = append(errs, fetcherNeeds(app, "Issuer")...)
	if len(errs) > 0 {
		return nil, errs
	}

	return buildIssuer(app, cfg, keys, u.Path), nil
}

// buildIssuer returns the Issuer of checked settings on app.
func buildIssuer(app *velocity.App, cfg Config, keys []issuerKey, base string) *Issuer {
	// Build the limiters on the app's store; their settings are fixed and
	// valid.
	fetches, _ := ratelimit.New(ratelimit.Config{Name: "oauth-documents", Rate: docFetches, Per: time.Minute, Burst: docFetches}, app.RateLimits)
	registers, _ := ratelimit.New(ratelimit.Config{Name: "oauth-register", Rate: registrations, Per: time.Minute, Burst: registrations}, app.RateLimits)

	i := &Issuer{
		url: cfg.IssuerURL, base: base, keys: keys,
		resources: slices.Clone(cfg.IssuerResources), scopes: slices.Clone(cfg.IssuerScopes),
		accessTTL: cfg.IssuerAccessTTL, refreshTTL: cfg.IssuerRefreshTTL, grace: cfg.IssuerRefreshGrace, codeTTL: cfg.IssuerCodeTTL, consentTTL: cfg.IssuerConsentTTL,
		registration: cfg.IssuerRegistration,
		d:            app.DB,
		sealer:       app.Keys, client: app.HTTPClient, docs: app.Cache.Space(docSpace), fetches: fetches, registers: registers, log: app.Log,
	}
	for _, k := range keys {
		i.verify = append(i.verify, jose.Key{ID: k.kid, Alg: jose.EdDSA, Public: k.priv.Public()})
	}

	return i
}

// issuerKeys returns the keys of seeds, each the standard base64, with
// padding, of a 32-byte Ed25519 seed, as auth/jwt takes its key.
func issuerKeys(seeds []config.Secret) ([]issuerKey, error) {
	bad := config.Invalid("oauth", "IssuerKeys", config.Secret(""), "must be one or more standard base64 32-byte Ed25519 seeds, none all zero, none twice")
	if len(seeds) == 0 {
		return nil, bad
	}

	var keys []issuerKey
	for _, s := range seeds {
		seed, err := base64.StdEncoding.Strict().DecodeString(string(s))
		if err != nil || len(seed) != ed25519.SeedSize || [ed25519.SeedSize]byte(seed) == [ed25519.SeedSize]byte{} {
			return nil, bad
		}

		priv := ed25519.NewKeyFromSeed(seed)
		sum := sha256.Sum256(priv.Public().(ed25519.PublicKey))
		kid := base64.RawURLEncoding.EncodeToString(sum[:8])
		if slices.ContainsFunc(keys, func(k issuerKey) bool { return k.kid == kid }) {
			return nil, bad
		}

		keys = append(keys, issuerKey{kid: kid, priv: priv})
	}

	return keys, nil
}

// verifyKeys returns the Issuer's keys named kid, all for "": the
// Resource checks the Issuer's tokens with them, in process.
func (i *Issuer) verifyKeys(_ context.Context, kid string) ([]jose.Key, error) {
	return match(i.verify, kid), nil
}

// endpoint returns the URL of the Issuer's endpoint name.
func (i *Issuer) endpoint(name string) string { return i.url + "/oauth/" + name }

// Metadata returns the authorization server metadata.
func (i *Issuer) Metadata() ServerMetadata {
	md := ServerMetadata{
		Issuer:                   i.url,
		AuthorizationEndpoint:    i.endpoint("authorize"),
		TokenEndpoint:            i.endpoint("token"),
		JWKSURI:                  i.endpoint("jwks"),
		RevocationEndpoint:       i.endpoint("revoke"),
		ScopesSupported:          slices.Clone(i.scopes),
		ResponseTypes:            []string{"code"},
		GrantTypes:               []string{"authorization_code", "refresh_token"},
		TokenAuthMethods:         []string{"none", "client_secret_basic", "client_secret_post"},
		CodeChallengeMethods:     []string{"S256"},
		IssResponseParameter:     true,
		ClientIDMetadataDocument: true,
	}
	if i.registration {
		md.RegistrationEndpoint = i.endpoint("register")
	}

	return md
}

// Mount serves the issuer's metadata, JWKS, token, revoke and, when on,
// register endpoints on router with no auth, and its authorize endpoint
// behind mw, which must find the signed-in user. The authorize endpoint
// checks the query's shape, then runs mw, then fetches a client ID metadata
// document, then checks redirect_uri and resource; a checked request goes
// to consent, which reads it with ConsentOf and renders the page.
func (i *Issuer) Mount(router *web.Router, consent web.Handler, mw ...web.Middleware) {
	// Refuse a mount that cannot answer, at boot.
	if consent == nil {
		panic("oauth: Issuer.Mount with a nil consent handler")
	}

	// The metadata and the keys.
	u, _ := url.Parse(i.url)
	router.Handle("GET "+strings.TrimPrefix(wellKnown(u, serverWellKnown), u.Scheme+"://"+u.Host), func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Cache-Control", metadataMaxAge)

		return web.JSON(w, i.Metadata())
	})
	router.Handle("GET "+i.base+"/oauth/jwks", i.jwks)

	// The endpoints a client calls.
	router.Handle("GET "+i.base+"/oauth/authorize", i.authorize(consent, mw))
	router.Handle("POST "+i.base+"/oauth/token", i.token)
	router.Handle("POST "+i.base+"/oauth/revoke", i.revoke)
	if i.registration {
		router.Handle("POST "+i.base+"/oauth/register", i.register)
	}
}

// publicJWK is one public key as the JWKS names it (RFC 8037, section 2).
type publicJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	X   string `json:"x"`
}

// jwks serves every key, which a token's kid names.
func (i *Issuer) jwks(w http.ResponseWriter, _ *http.Request) error {
	keys := make([]publicJWK, len(i.keys))
	for n, k := range i.keys {
		keys[n] = publicJWK{Kty: "OKP", Crv: "Ed25519", Kid: k.kid, Alg: jose.EdDSA, Use: "sig", X: base64.RawURLEncoding.EncodeToString(k.priv.Public().(ed25519.PublicKey))}
	}

	w.Header().Set("Cache-Control", metadataMaxAge)

	return web.JSON(w, map[string][]publicJWK{"keys": keys})
}

// ---- authorize ----

// authQuery is an authorize request whose shape is checked.
type authQuery struct {
	clientID, redirectURI, challenge, state, resource string
	scopes                                            []string
}

// queryKey and consentKey are the context keys of the checked query and
// the consent.
type (
	queryKey   struct{}
	consentKey struct{}
)

// authStart is the checked query and the start cookie's nonce.
type authStart struct {
	q     authQuery
	nonce string
}

// pending is one consent the start cookie waits for: its nonce and when
// it ends. The cookie holds the last maxPending, sealed together, so
// consents in several tabs each work.
type pending struct {
	Nonce   string `json:"n"`
	Expires int64  `json:"e"`
}

// maxPending is the most consents the start cookie waits for at once.
const maxPending = 5

// pendingOf returns the consents r's start cookie waits for that have not
// ended; none for a missing or broken cookie.
func (i *Issuer) pendingOf(r *http.Request) []pending {
	var p []pending
	if ck, err := r.Cookie(startCookie); err != nil || !i.unseal(purposeStart, ck.Value, &p) {
		return nil
	}

	at := time.Now().Unix()

	return slices.DeleteFunc(p, func(x pending) bool { return at >= x.Expires })
}

// setPending sets the start cookie to p, or deletes it when p is empty.
func (i *Issuer) setPending(w http.ResponseWriter, p []pending) {
	ck := &http.Cookie{Name: startCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}
	if len(p) > 0 {
		ck.Value, ck.MaxAge = i.seal(purposeStart, p), int(i.consentTTL.Seconds())
	}

	http.SetCookie(w, ck)
}

// authorize returns the authorize endpoint: shape, then mw, then the
// client, redirect and resource checks, then consent.
func (i *Issuer) authorize(consent web.Handler, mw []web.Middleware) web.Handler {
	// Wrap the checks in mw, the first outermost.
	inner := web.Handler(func(w http.ResponseWriter, r *http.Request) error { return i.checked(w, r, consent) })
	for _, m := range slices.Backward(mw) {
		inner = m(inner)
	}

	return func(w http.ResponseWriter, r *http.Request) error {
		// No page of the flow may be framed.
		noFrame(w.Header())

		// Check the shape before anything else: an error is a page.
		q, err := shape(r.URL.Query())
		if err != nil {
			return page(w, http.StatusBadRequest, err.Error())
		}

		// Bind the flow to this browser for the time it takes to sign in
		// and read the page, beside the consents it already waits for.
		nonce := rand.Text()
		p := append(i.pendingOf(r), pending{Nonce: nonce, Expires: time.Now().Add(i.consentTTL).Unix()})
		i.setPending(w, p[max(0, len(p)-maxPending):])
		ctx := context.WithValue(r.Context(), queryKey{}, authStart{q, nonce})

		return inner(w, r.WithContext(ctx))
	}
}

// shape checks an authorize query: each parameter once, response_type
// code, PKCE S256, one resource, and the lengths (RFC 6749, section 3.1;
// OAuth 2.1, section 4.1.1; RFC 8707, section 2).
func shape(v url.Values) (authQuery, error) {
	// Each parameter at most once, none too long.
	for k, vals := range v {
		if len(vals) != 1 || len(vals[0]) > maxParam {
			return authQuery{}, fmt.Errorf("oauth: the parameter %q is repeated or too long", k)
		}
	}

	// The parameters the flow needs.
	q := authQuery{clientID: v.Get("client_id"), redirectURI: v.Get("redirect_uri"), challenge: v.Get("code_challenge"), state: v.Get("state"), resource: v.Get("resource"), scopes: strings.Fields(v.Get("scope"))}
	switch {
	case v.Get("response_type") != "code":
		return q, errors.New("oauth: response_type must be code")
	case q.clientID == "":
		return q, errors.New("oauth: client_id is missing")
	case q.redirectURI == "":
		return q, errors.New("oauth: redirect_uri is missing")
	case v.Get("code_challenge_method") != "S256" || len(q.challenge) != minVerifier || !unreservedOnly(q.challenge):
		return q, errors.New("oauth: PKCE with code_challenge_method S256 is required")
	case q.resource == "":
		return q, errors.New("oauth: exactly one resource is required")
	case !validScopes(q.scopes):
		return q, errors.New("oauth: scope must be at most 32 scope tokens, none twice")
	}

	return q, nil
}

// checked runs after mw found the user: it finds the client, checks the
// redirect URI, then the resource and scopes, and hands the checked
// request to consent.
func (i *Issuer) checked(w http.ResponseWriter, r *http.Request, consent web.Handler) error {
	// The middleware must have found the user, acting for themselves.
	user, err := directUser(r)
	if err != nil {
		return err
	}

	ctx := r.Context()
	st := ctx.Value(queryKey{}).(authStart)
	q := st.q

	// Find the client, fetching its document only now that the user is
	// signed in; a refused client gets a page, never a redirect.
	c, host, app, err := i.findClient(ctx, user, q.clientID)
	switch {
	case errors.Is(err, errTooMany):
		return page(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, errUnknownClient):
		i.refuseClient(ctx, q.clientID, "metadata")
		return page(w, http.StatusBadRequest, err.Error())
	case err != nil:
		return err
	}

	if !matchRedirect(c.RedirectURIs, q.redirectURI) {
		i.refuseClient(ctx, q.clientID, "redirect")
		return page(w, http.StatusBadRequest, "oauth: redirect_uri is not one the client registered")
	}

	// The redirect URI matches: errors go back to a client the app added,
	// and are a page for any other.
	if !slices.Contains(i.resources, q.resource) {
		return i.refuseAuth(w, r, app, q, "invalid_target")
	}

	scopes := q.scopes
	if len(scopes) == 0 {
		scopes = slices.Clone(i.scopes)
	}

	if !subset(scopes, i.scopes) {
		return i.refuseAuth(w, r, app, q, "invalid_scope")
	}

	// Seal the request for the form, bound to the user and the browser.
	form := i.seal(purposeConsent, consentForm{
		User: user, Nonce: st.nonce, ClientID: c.ID, ClientName: c.Name, RedirectURI: q.redirectURI,
		Resource: q.resource, Scopes: scopes, State: q.state, Challenge: q.challenge, Expires: time.Now().Add(i.consentTTL).Unix(),
	})

	// Hand it to the consent page.
	ru, _ := url.Parse(q.redirectURI)
	cs := &Consent{Client: c, ClientHost: host, RedirectHost: ru.Host, LocalOnly: allLoopback(c.RedirectURIs), Resource: q.resource, Scopes: scopes, Form: form}

	return consent(w, r.WithContext(context.WithValue(ctx, consentKey{}, cs)))
}

// errDelegated is a consent asked of or answered by any caller but the
// user signed in through the session, such as an agent or an API key:
// only the user, in a browser, may grant access.
var errDelegated = problem.New(problem.Forbidden, "oauth: only the user, signed in through the session, may consent")

// directUser returns the request's user when the caller is that user,
// signed in through the session: errSignIn with no user, errDelegated for
// any other caller. The rule allows, it never lists what to refuse: a
// session caller's Via is "session", both for the session driver, whose
// challenge is Session, and after auth.Login; every token credential
// (bearer, a JWT, apikey:..., oauth...) and any driver added later is
// refused.
func directUser(r *http.Request) (string, error) {
	user, ok := auth.User(r)
	if !ok {
		return "", errSignIn
	}

	if c := auth.CallerOf(r); c.Kind != auth.KindUser || c.For != "" || c.Via != "session" {
		return "", errDelegated
	}

	return user, nil
}

// refuseAuth answers an authorize request refused after its redirect URI
// matched: back to the client with code when the app added it, else a
// page naming code, since a metadata document or a registered client is
// anyone's.
func (i *Issuer) refuseAuth(w http.ResponseWriter, r *http.Request, app bool, q authQuery, code string) error {
	if !app {
		return page(w, http.StatusBadRequest, "oauth: "+code)
	}

	return i.back(w, r, q.redirectURI, url.Values{"error": {code}}, q.state)
}

// consentForm is the sealed request a consent page posts back.
type consentForm struct {
	User        string   `json:"u"`
	Nonce       string   `json:"n"`
	ClientID    string   `json:"c"`
	ClientName  string   `json:"cn"`
	RedirectURI string   `json:"r"`
	Resource    string   `json:"res"`
	Scopes      []string `json:"s"`
	State       string   `json:"st"`
	Challenge   string   `json:"pk"`
	Expires     int64    `json:"e"`
}

// seal encodes v as JSON and seals it for purpose. It cannot fail: the
// keyring is the app's, the purposes are set, and v is bounded far below
// what crypt takes.
func (i *Issuer) seal(purpose string, v any) string {
	b, _ := json.Marshal(v)
	s, _ := i.sealer.Encrypt(purpose, b)

	return s
}

// unseal opens s, sealed for purpose, into v; any failure is false.
func (i *Issuer) unseal(purpose, s string, v any) bool {
	b, err := i.sealer.Decrypt(purpose, s)

	return err == nil && json.Unmarshal(b, v) == nil
}

// subset reports whether every one of a is in b.
func subset(a, b []string) bool {
	return !slices.ContainsFunc(a, func(s string) bool { return !slices.Contains(b, s) })
}

// noFrame keeps a page out of frames.
// The app's own Content-Security-Policy stays: browsers enforce every
// policy sent, so this one is added beside it, once.
func noFrame(h http.Header) {
	h.Set("X-Frame-Options", "DENY")
	if !slices.Contains(h.Values("Content-Security-Policy"), frameNone) {
		h.Add("Content-Security-Policy", frameNone)
	}
}

// frameNone is the policy that keeps a page out of every frame.
const frameNone = "frame-ancestors 'none'"

// page writes an error page with status and msg, never a redirect.
func page(w http.ResponseWriter, status int, msg string) error {
	h := w.Header()
	noFrame(h)
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, err := io.WriteString(w, msg+"\n")

	return err
}

// back sends the browser to redirect with v, the state and iss (RFC 6749,
// section 4.1.2; RFC 9207, section 2).
func (i *Issuer) back(w http.ResponseWriter, r *http.Request, redirect string, v url.Values, state string) error {
	// Add the state and the issuer.
	if state != "" {
		v.Set("state", state)
	}

	v.Set("iss", i.url)
	sep := "?"
	if strings.Contains(redirect, "?") {
		sep = "&"
	}

	// A POST is answered 303, so the browser follows with a GET.
	status := http.StatusFound
	if r.Method == http.MethodPost {
		status = http.StatusSeeOther
	}

	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, redirect+sep+v.Encode(), status)

	return nil
}

// ConsentOf returns the checked authorization request a consent handler
// renders.
func ConsentOf(r *http.Request) (*Consent, bool) {
	c, ok := r.Context().Value(consentKey{}).(*Consent)

	return c, ok
}

// ---- clients ----

// The client lookup failures that are pages, not server errors.
var (
	errUnknownClient = errors.New("oauth: the client is unknown or its metadata document is not valid")
	errTooMany       = errors.New("oauth: too many client metadata fetches; try again in a minute")
)

// findClient returns the client id names, for a metadata document client
// its host, and whether the app added it with AddClient. A client with a
// row is that row; a removed one is refused; an https ID without one is a
// metadata document, fetched only on a cache miss and at most docFetches a
// minute for user.
func (i *Issuer) findClient(ctx context.Context, user, id string) (Client, string, bool, error) {
	// A client with a row is that row, unless it was removed.
	c, _, origin, err := i.registered(ctx, id)
	switch {
	case err == nil && origin == originRemoved:
		return Client{}, "", false, errUnknownClient
	case err == nil:
		return c, "", origin == originApp, nil
	case !errors.Is(err, errUnknownClient):
		return Client{}, "", false, err
	case !strings.HasPrefix(id, "https:"):
		return Client{}, "", false, errUnknownClient
	}

	// A document client: an https URL with a path, on a public host.
	u, err := url.Parse(id)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path == "" || u.Path == "/" || u.String() != id || !publicHost(u.Hostname()) {
		return Client{}, "", false, errUnknownClient
	}

	// Take the kept document, else fetch it within the user's limit; a
	// cache error is a miss, and a limiter error a refusal.
	key := hashHex(id)
	raw, hit, _ := i.docs.Get(ctx, key)
	if !hit {
		if allowed, _, err := i.fetches.Allow(ctx, user); err != nil || !allowed {
			return Client{}, "", false, errTooMany
		}

		// A document answered from another URL, after a redirect, is not
		// the client's own: refused before it is kept.
		b, h, final, err := fetchMax(ctx, i.client, id, maxDoc)
		if err != nil || final != id {
			return Client{}, "", false, errUnknownClient
		}

		raw = b
		_ = i.docs.Set(ctx, key, raw, docMaxAge(h.Get("Cache-Control")))
	}

	// Read it.
	c, ok := parseDoc(id, raw)
	if !ok {
		return Client{}, "", false, errUnknownClient
	}

	return c, u.Host, false, nil
}

// docMaxAge returns the max-age of cc clamped to minDocAge..maxDocAge, or
// docAge when it has none.
func docMaxAge(cc string) time.Duration {
	for part := range strings.SplitSeq(cc, ",") {
		v, ok := strings.CutPrefix(strings.TrimSpace(strings.ToLower(part)), "max-age=")
		if n, err := strconv.Atoi(v); ok && err == nil {
			return min(max(time.Duration(n)*time.Second, minDocAge), maxDocAge)
		}
	}

	return docAge
}

// clientDoc is a client ID metadata document (the draft's section 4; RFC
// 7591, section 2).
type clientDoc struct {
	ClientID     string   `json:"client_id"`
	ClientName   string   `json:"client_name"`
	ClientURI    string   `json:"client_uri"`
	LogoURI      string   `json:"logo_uri"`
	RedirectURIs []string `json:"redirect_uris"`
	AuthMethod   string   `json:"token_endpoint_auth_method"`
}

// parseDoc returns the client of raw, the document at id, and false when
// the Issuer does not take it: its client_id must be id, its redirect URIs
// valid, and it must be a public client.
func parseDoc(id string, raw []byte) (Client, bool) {
	// Check the document.
	var d clientDoc
	if json.Unmarshal(raw, &d) != nil || d.ClientID != id || !validRedirects(d.RedirectURIs) || d.AuthMethod != "" && d.AuthMethod != "none" || !validName(d.ClientName, true) {
		return Client{}, false
	}

	// Keep only https links.
	c := Client{ID: id, Name: d.ClientName, RedirectURIs: d.RedirectURIs}
	if isHTTPS(d.ClientURI) {
		c.URI = d.ClientURI
	}

	if isHTTPS(d.LogoURI) {
		c.Logo = d.LogoURI
	}

	return c, true
}

// publicHost reports whether host may serve a metadata document: not
// localhost and not an IP literal outside the public internet. A name that
// resolves to a private address is refused by app.HTTPClient's dial guard.
func publicHost(host string) bool {
	if h := strings.ToLower(host); h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return false
	}

	a, err := netip.ParseAddr(host)
	if err != nil {
		return true
	}

	a = a.Unmap()

	return a.IsGlobalUnicast() && !a.IsPrivate()
}

// validName reports whether n is at most maxName bytes with no control
// character, and not blank unless empty is allowed.
func validName(n string, empty bool) bool {
	return (empty || strings.TrimSpace(n) != "") && len(n) <= maxName && !strings.ContainsFunc(n, isControl)
}

// validRedirects reports whether uris are 1 to maxRedirects valid redirect
// URIs.
func validRedirects(uris []string) bool {
	return len(uris) > 0 && len(uris) <= maxRedirects && !slices.ContainsFunc(uris, func(s string) bool { return !validRedirect(s) })
}

// validRedirect reports whether s may be a redirect URI: https with a
// host, or http on a loopback host (RFC 8252, sections 7.3 and 8.3), with
// no user or fragment.
func validRedirect(s string) bool {
	u, err := url.Parse(s)
	if err != nil || len(s) > maxParam || u.Host == "" || u.User != nil || strings.Contains(s, "#") {
		return false
	}

	return u.Scheme == "https" || u.Scheme == "http" && loopback(u.Hostname())
}

// loopback reports whether host is localhost or a loopback address.
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}

	a, err := netip.ParseAddr(host)

	return err == nil && a.IsLoopback()
}

// allLoopback reports whether every one of uris, each valid, is http on a
// loopback host.
func allLoopback(uris []string) bool {
	return !slices.ContainsFunc(uris, func(s string) bool { return !strings.HasPrefix(s, "http:") })
}

// matchRedirect reports whether got is one of uris: exactly, or for http on
// a loopback host, with any port (RFC 8252, section 7.3).
func matchRedirect(uris []string, got string) bool {
	g, err := url.Parse(got)
	if err != nil {
		return false
	}

	for _, s := range uris {
		if s == got {
			return true
		}

		u, _ := url.Parse(s)
		if u.Scheme == "http" && g.Scheme == "http" && loopback(u.Hostname()) && u.Hostname() == g.Hostname() && u.EscapedPath() == g.EscapedPath() && u.RawQuery == g.RawQuery && g.User == nil && !strings.Contains(got, "#") {
			return true
		}
	}

	return false
}

// The origins of a client row: added by the app with AddClient, by anyone
// through RFC 7591 registration, or removed, the mark RemoveClient leaves
// for a metadata document client so its document is not taken again.
const (
	originApp      = "app"
	originRegister = "register"
	originRemoved  = "removed"
)

// clientRow is a row of oauth_clients.
type clientRow struct {
	ID           string `db:"id"`
	Name         string `db:"name"`
	URI          string `db:"uri"`
	Logo         string `db:"logo"`
	RedirectURIs string `db:"redirect_uris"`
	SecretHash   []byte `db:"secret_hash"`
	Origin       string `db:"origin"`
}

// registered returns the registered client id, its secret's hash, nil for
// a public client, and its origin, or errUnknownClient.
func (i *Issuer) registered(ctx context.Context, id string) (Client, []byte, string, error) {
	// Find the row.
	rows, err := db.Query[clientRow](ctx, i.d, `SELECT id, name, uri, logo, redirect_uris, secret_hash, origin FROM oauth_clients WHERE id = $1`, id)
	if err != nil {
		return Client{}, nil, "", fmt.Errorf("oauth: find client: %w", err)
	}

	if len(rows) == 0 {
		return Client{}, nil, "", errUnknownClient
	}

	// Read it.
	r := rows[0]
	c := Client{ID: r.ID, Name: r.Name, URI: r.URI, Logo: r.Logo, Confidential: len(r.SecretHash) > 0}
	_ = json.Unmarshal([]byte(r.RedirectURIs), &c.RedirectURIs)

	return c, r.SecretHash, r.Origin, nil
}

// refuseClient emits ClientRefused.
func (i *Issuer) refuseClient(ctx context.Context, id, reason string) {
	if clientRefused.On() {
		clientRefused.Emit(ctx, ClientRefused{ClientID: id, Reason: reason})
	}
}

// AddClient registers a client through q and returns it with its secret,
// "" for a public client: show the secret once and keep it nowhere.
func (i *Issuer) AddClient(ctx context.Context, q db.Querier, s ClientSpec) (Client, string, error) {
	return i.addClient(ctx, q, s, originApp)
}

// addClient is AddClient for a client of origin.
func (i *Issuer) addClient(ctx context.Context, q db.Querier, s ClientSpec, origin string) (Client, string, error) {
	// Check the spec; an empty ID gets a random one.
	s.ID = cmp.Or(s.ID, rand.Text())
	if len(s.ID) > maxID || strings.ContainsFunc(s.ID, func(r rune) bool { return r <= ' ' || r > '~' }) || !validName(s.Name, false) || !validRedirects(s.RedirectURIs) {
		return Client{}, "", errClientSpec
	}

	// Make the secret of a confidential client, and keep only its hash.
	var secret string
	var hash []byte
	if s.Confidential {
		secret = rand.Text() + rand.Text()
		hash = hashOf(secret)
	}

	// Replace the mark of a removed client of that ID, then store it.
	if _, err := db.Exec(ctx, q, `DELETE FROM oauth_clients WHERE id = $1 AND origin = 'removed'`, s.ID); err != nil {
		return Client{}, "", fmt.Errorf("oauth: add client: %w", err)
	}

	uris, _ := json.Marshal(s.RedirectURIs)
	if _, err := db.Exec(ctx, q, `INSERT INTO oauth_clients (id, name, redirect_uris, secret_hash, origin, created_at) VALUES ($1, $2, $3, $4, $5, $6)`, s.ID, s.Name, string(uris), hash, origin, now()); err != nil {
		return Client{}, "", fmt.Errorf("oauth: add client: %w", err)
	}

	return Client{ID: s.ID, Name: s.Name, RedirectURIs: slices.Clone(s.RedirectURIs), Confidential: s.Confidential}, secret, nil
}

// gone is a grant a DELETE ... RETURNING removed.
type gone struct {
	ID     string `db:"id"`
	UserID string `db:"user_id"`
}

// RemoveClient deletes client id and revokes its grants.
//
// A client with an https ID, a metadata document's, is left as a removed
// mark, so its document is not taken again until AddClient adds that ID.
func (i *Issuer) RemoveClient(ctx context.Context, id string) error {
	// Remove it, with its grants, in one transaction.
	return i.d.Tx(ctx, func(tx *db.Tx) error {
		// Revoke the client's grants, each one deleted named for its event.
		grants, err := db.Query[gone](ctx, tx, `DELETE FROM oauth_grants WHERE client_id = $1 RETURNING id, user_id`, id)
		if err != nil {
			return fmt.Errorf("oauth: remove client: %w", err)
		}

		// Then the client's row.
		n, err := db.Exec(ctx, tx, `DELETE FROM oauth_clients WHERE id = $1`, id)
		if err != nil {
			return fmt.Errorf("oauth: remove client: %w", err)
		}

		// A document client gets the removed mark; any other must have
		// had a row or a grant.
		if strings.HasPrefix(id, "https:") {
			if _, err := db.Exec(ctx, tx, `INSERT INTO oauth_clients (id, name, redirect_uris, origin, created_at) VALUES ($1, '', '[]', 'removed', $2)`, id, now()); err != nil {
				return fmt.Errorf("oauth: remove client: %w", err)
			}
		} else if n == 0 && len(grants) == 0 {
			return errNoClient
		}

		// Tell the listeners once it commits.
		tx.AfterCommit(func() {
			for _, g := range grants {
				revoked(ctx, g.UserID, g.ID, "client-removed")
			}
		})

		return nil
	})
}

// ---- consent ----

// form returns the consent form posted in r, checked: a write from this
// origin, the signed-in user's, from the browser that started it, in time.
func (i *Issuer) form(w http.ResponseWriter, r *http.Request) (consentForm, string, error) {
	// Only a write from this origin, by a signed-in user.
	if err := web.CrossOrigin(r); err != nil {
		return consentForm{}, "", err
	}

	user, err := directUser(r)
	if err != nil {
		return consentForm{}, "", err
	}

	// Open the form and find its consent in the start cookie.
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	var f consentForm
	ok := i.unseal(purposeConsent, r.PostFormValue(FormField), &f)
	p := i.pendingOf(r)
	k := slices.IndexFunc(p, func(x pending) bool { return x.Nonce == f.Nonce })
	if !ok || k < 0 || f.User != user || time.Now().Unix() >= f.Expires {
		return consentForm{}, "", errForm
	}

	// That consent is used up; the others still wait.
	i.setPending(w, slices.Delete(p, k, k+1))

	return f, user, nil
}

// Approve answers the consent form posted in r for the signed-in user,
// granting scopes, which must be among those asked.
func (i *Issuer) Approve(w http.ResponseWriter, r *http.Request, scopes []string) error {
	// Check the form and the scopes.
	f, user, err := i.form(w, r)
	if err != nil {
		return err
	}

	if !subset(scopes, f.Scopes) {
		return errGranted
	}

	ctx := r.Context()

	// Store the grant with its code's hash, only while its client is
	// there: a client with a row still has it, a document client was not
	// removed. A client evicted or removed since the form grants nothing.
	id, code, at := rand.Text(), rand.Text()+rand.Text(), now()
	granted, _ := json.Marshal(slices.Concat([]string{}, scopes))
	n, err := db.Exec(ctx, i.d, `INSERT INTO oauth_grants (id, user_id, client_id, client_name, resource, scopes, code_hash, code_expires_at, code_challenge, redirect_uri, created_at, used_at)
SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11 WHERE NOT EXISTS (SELECT 1 FROM oauth_clients WHERE id = $3 AND origin = 'removed') AND ($12 OR EXISTS (SELECT 1 FROM oauth_clients WHERE id = $3))`,
		id, user, f.ClientID, f.ClientName, f.Resource, string(granted), hashOf(code), at.Add(i.codeTTL), f.Challenge, f.RedirectURI, at, strings.HasPrefix(f.ClientID, "https:"))
	switch {
	case err != nil:
		return fmt.Errorf("oauth: store grant: %w", err)
	case n == 0:
		return errClientGone
	}

	// Tell the listeners, prune, and send the code back.
	if grantCreated.On() {
		c := auth.CallerOf(r)
		grantCreated.Emit(ctx, GrantCreated{User: user, ClientID: f.ClientID, Resource: f.Resource, Scopes: slices.Clone(scopes), By: c.Kind + ":" + c.ID})
	}

	i.prune(ctx)

	return i.back(w, r, f.RedirectURI, url.Values{"code": {code}}, f.State)
}

// Deny answers the consent form posted in r with access_denied.
func (i *Issuer) Deny(w http.ResponseWriter, r *http.Request) error {
	f, _, err := i.form(w, r)
	if err != nil {
		return err
	}

	return i.back(w, r, f.RedirectURI, url.Values{"error": {"access_denied"}}, f.State)
}

// ---- grants ----

// grantCols are the columns of oauth_grants that grantRow reads.
const grantCols = `id, user_id, client_id, client_name, resource, scopes, code_hash, code_expires_at, code_challenge, redirect_uri, refresh_hash, refresh_prev_hash, refresh_replaced_at, refresh_expires_at, created_at, used_at`

// grantRow is a row of oauth_grants.
type grantRow struct {
	ID                string     `db:"id"`
	UserID            string     `db:"user_id"`
	ClientID          string     `db:"client_id"`
	ClientName        string     `db:"client_name"`
	Resource          string     `db:"resource"`
	Scopes            string     `db:"scopes"`
	CodeHash          []byte     `db:"code_hash"`
	CodeExpiresAt     *time.Time `db:"code_expires_at"`
	CodeChallenge     *string    `db:"code_challenge"`
	RedirectURI       string     `db:"redirect_uri"`
	RefreshHash       []byte     `db:"refresh_hash"`
	RefreshPrevHash   []byte     `db:"refresh_prev_hash"`
	RefreshReplacedAt *time.Time `db:"refresh_replaced_at"`
	RefreshExpiresAt  *time.Time `db:"refresh_expires_at"`
	CreatedAt         time.Time  `db:"created_at"`
	UsedAt            time.Time  `db:"used_at"`
}

// scopes returns the row's scopes.
func (g grantRow) scopes() []string {
	var s []string
	_ = json.Unmarshal([]byte(g.Scopes), &s)

	return s
}

// Grants returns user's grants, newest first.
func (i *Issuer) Grants(ctx context.Context, user string) ([]Grant, error) {
	// Read them.
	rows, err := db.Query[grantRow](ctx, i.d, `SELECT `+grantCols+` FROM oauth_grants WHERE user_id = $1 AND refresh_hash IS NOT NULL ORDER BY created_at DESC, id DESC`, user)
	if err != nil {
		return nil, fmt.Errorf("oauth: grants: %w", err)
	}

	grants := make([]Grant, len(rows))
	for n, g := range rows {
		grants[n] = Grant{ID: g.ID, User: g.UserID, ClientID: g.ClientID, ClientName: g.ClientName, Resource: g.Resource, Scopes: g.scopes(), Created: g.CreatedAt, Used: g.UsedAt}
	}

	return grants, nil
}

// Revoke deletes user's grant id: its refresh token stops at once, its
// access tokens at their expiry.
func (i *Issuer) Revoke(ctx context.Context, user, id string) error {
	// Delete it.
	n, err := db.Exec(ctx, i.d, `DELETE FROM oauth_grants WHERE id = $1 AND user_id = $2`, id, user)
	switch {
	case err != nil:
		return fmt.Errorf("oauth: revoke: %w", err)
	case n == 0:
		return errNoGrant
	}

	revoked(ctx, user, id, "user")

	return nil
}

// RevokeAll deletes every grant of user.
func (i *Issuer) RevokeAll(ctx context.Context, user string) error {
	// Delete them, each one deleted named for its event.
	ids, err := db.Query[string](ctx, i.d, `DELETE FROM oauth_grants WHERE user_id = $1 RETURNING id`, user)
	if err != nil {
		return fmt.Errorf("oauth: revoke all: %w", err)
	}

	for _, id := range ids {
		revoked(ctx, user, id, "user")
	}

	return nil
}

// revoked emits GrantRevoked.
func revoked(ctx context.Context, user, id, reason string) {
	if grantRevoked.On() {
		grantRevoked.Emit(ctx, GrantRevoked{User: user, GrantID: id, Reason: reason})
	}
}

// Live reports whether grant id still exists: true only for a definite
// yes. It is the check mcp.Live takes for the oauth credentials of this
// Issuer's tokens.
func (i *Issuer) Live(ctx context.Context, id string) (bool, error) {
	// Find it, still live.
	ids, err := db.Query[string](ctx, i.d, `SELECT id FROM oauth_grants WHERE id = $1 AND refresh_expires_at > $2`, id, now())
	if err != nil {
		return false, fmt.Errorf("oauth: live: %w", err)
	}

	return len(ids) == 1, nil
}

// prune deletes up to 100 dead grants, codes never redeemed and refresh
// tokens past their life, at most once a pruneEvery in this process. A
// failure is a warning line.
func (i *Issuer) prune(ctx context.Context) {
	// Skip a prune inside the minute.
	i.mu.Lock()
	if time.Since(i.pruned) < pruneEvery {
		i.mu.Unlock()
		return
	}

	i.pruned = time.Now()
	i.mu.Unlock()

	// Delete; the request's end does not stop it.
	_, err := db.Exec(context.WithoutCancel(ctx), i.d, `DELETE FROM oauth_grants WHERE id IN (SELECT id FROM oauth_grants WHERE (refresh_hash IS NULL AND code_expires_at < $1) OR refresh_expires_at < $1 LIMIT 100)`, now())
	if err != nil {
		i.log.Warn(ctx, "oauth: prune failed", "error", err.Error())
	}
}

// ---- token, revoke, register ----

// tokenError writes an OAuth error answer (RFC 6749, section 5.2).
func tokenError(w http.ResponseWriter, status int, code string) error {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	if status == http.StatusUnauthorized {
		h.Set("WWW-Authenticate", `Basic realm="oauth"`)
	}

	return web.JSONStatus(w, status, map[string]string{"error": code})
}

// errBadClient is a client that failed to authenticate.
var errBadClient = errors.New("oauth: client authentication failed")

// authClient returns the ID of the client of a token or revoke request,
// authenticated: a registered confidential client by its secret, in Basic
// or in the form, compared in constant time; a public one, registered or a
// metadata document, by its ID alone (RFC 6749, section 2.3.1).
func (i *Issuer) authClient(r *http.Request) (string, error) {
	// Take the credentials from one place only.
	id, secret, basic := r.BasicAuth()
	if basic {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
		if r.PostForm.Has("client_secret") || r.PostForm.Has("client_id") && r.PostForm.Get("client_id") != id {
			return "", errBadClient
		}
	} else {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}

	// A client with a row: its secret's hash must match, or both be absent.
	// An https ID without one is a metadata document client, public; a
	// removed one is refused.
	_, hash, origin, err := i.registered(r.Context(), id)
	switch {
	case errors.Is(err, errUnknownClient) && strings.HasPrefix(id, "https:") && secret == "":
		return id, nil
	case errors.Is(err, errUnknownClient) || err == nil && origin == originRemoved:
		return "", errBadClient
	case err != nil:
		return "", err
	case len(hash) == 0 && secret == "":
		return id, nil
	case len(hash) == 0 || subtle.ConstantTimeCompare(hashOf(secret), hash) != 1:
		return "", errBadClient
	}

	return id, nil
}

// clientOf reads the form of a token or revoke request and authenticates
// its client; ok is false when it answered with an error.
func (i *Issuer) clientOf(w http.ResponseWriter, r *http.Request) (client string, ok bool, err error) {
	// Read the form, at most maxForm bytes.
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	if r.ParseForm() != nil {
		return "", false, tokenError(w, http.StatusBadRequest, "invalid_request")
	}

	// Authenticate the client.
	client, err = i.authClient(r)
	switch {
	case errors.Is(err, errBadClient):
		return "", false, tokenError(w, http.StatusUnauthorized, "invalid_client")
	case err != nil:
		return "", false, err
	}

	return client, true, nil
}

// token serves the token endpoint: authorization_code and refresh_token.
func (i *Issuer) token(w http.ResponseWriter, r *http.Request) error {
	client, ok, err := i.clientOf(w, r)
	if !ok {
		return err
	}

	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		return i.redeem(w, r, client)
	case "refresh_token":
		return i.refresh(w, r, client)
	}

	return tokenError(w, http.StatusBadRequest, "unsupported_grant_type")
}

// redeem trades a code for tokens. The code is used once, by a
// compare-and-set; a code used again by its own client revokes its grant.
// Another client's code is refused and revokes nothing, so a code read
// from a log or a Referer cannot end the user's grant.
func (i *Issuer) redeem(w http.ResponseWriter, r *http.Request, client string) error {
	// Find the grant of the code.
	ctx, f := r.Context(), r.PostForm
	rows, err := db.Query[grantRow](ctx, i.d, `SELECT `+grantCols+` FROM oauth_grants WHERE code_hash = $1`, hashOf(f.Get("code")))
	switch {
	case err != nil:
		return fmt.Errorf("oauth: find grant: %w", err)
	case len(rows) == 0 || rows[0].ClientID != client:
		return tokenError(w, http.StatusBadRequest, "invalid_grant")
	case rows[0].CodeExpiresAt == nil:
		return i.reused(ctx, w, rows[0], "code-reuse")
	}

	// Check it is this client's, in time, for this redirect, with the
	// verifier and the resource.
	g := rows[0]
	switch {
	case !time.Now().Before(*g.CodeExpiresAt) || f.Get("redirect_uri") != g.RedirectURI || g.CodeChallenge == nil || !pkceOK(f.Get("code_verifier"), *g.CodeChallenge):
		return tokenError(w, http.StatusBadRequest, "invalid_grant")
	case f.Has("resource") && f.Get("resource") != g.Resource:
		return tokenError(w, http.StatusBadRequest, "invalid_target")
	}

	// Claim the code, and start the refresh token.
	refresh, at := i.newRefresh(g.ID), now()
	n, err := db.Exec(ctx, i.d, `UPDATE oauth_grants SET code_expires_at = NULL, refresh_hash = $2, refresh_expires_at = $3, used_at = $4 WHERE id = $1 AND code_expires_at IS NOT NULL`, g.ID, hashOf(refresh), at.Add(i.refreshTTL), at)
	switch {
	case err != nil:
		return fmt.Errorf("oauth: redeem: %w", err)
	case n == 0:
		return i.reused(ctx, w, g, "code-reuse")
	}

	i.prune(ctx)

	return i.issue(w, g, g.scopes(), refresh)
}

// refresh trades a refresh token for new tokens, rotating it. The token
// replaced last still rotates once inside the grace, and the pair it made
// dies. Any other token of the grant, sealed by this app but neither of
// those, is a reuse, and revokes the grant; a token that does not open is
// refused and revokes nothing.
func (i *Issuer) refresh(w http.ResponseWriter, r *http.Request, client string) error {
	// Open the token and find its grant.
	ctx, f := r.Context(), r.PostForm
	rt := f.Get("refresh_token")
	id, sealed := i.grantOfRefresh(rt)
	if !sealed {
		return tokenError(w, http.StatusBadRequest, "invalid_grant")
	}

	g, found, err := i.grantByID(ctx, id)
	switch {
	case err != nil:
		return err
	case !found || g.ClientID != client || g.RefreshExpiresAt == nil || !time.Now().Before(*g.RefreshExpiresAt):
		return tokenError(w, http.StatusBadRequest, "invalid_grant")
	}

	// Check the scope asked, a subset, and the resource.
	scopes := g.scopes()
	if f.Has("scope") {
		asked := strings.Fields(f.Get("scope"))
		if !subset(asked, scopes) {
			return tokenError(w, http.StatusBadRequest, "invalid_scope")
		}

		scopes = asked
	}

	if f.Has("resource") && f.Get("resource") != g.Resource {
		return tokenError(w, http.StatusBadRequest, "invalid_target")
	}

	// Rotate it. A request in flight with the same token may have rotated
	// it first: read the row again, once, so this one gets the grace.
	h := hashOf(rt)
	next, n, reuse, err := i.rotate(ctx, g, h)
	if err == nil && n == 0 && !reuse {
		if g, found, err = i.grantByID(ctx, g.ID); err == nil && found {
			next, n, reuse, err = i.rotate(ctx, g, h)
		}
	}

	switch {
	case err != nil:
		return err
	case reuse:
		return i.reused(ctx, w, g, "refresh-reuse")
	case n == 0:
		return tokenError(w, http.StatusBadRequest, "invalid_grant")
	}

	i.prune(ctx)

	return i.issue(w, g, scopes, next)
}

// rotate replaces g's refresh token of hash h with next, a new one: the
// current token by a compare-and-set, the replaced one only inside the
// grace. n is the rows changed, 0 for a set another request won; reuse
// reports a token that is neither, which must revoke the grant.
func (i *Issuer) rotate(ctx context.Context, g grantRow, h []byte) (next string, n int64, reuse bool, err error) {
	next, at := i.newRefresh(g.ID), now()
	switch {
	case subtle.ConstantTimeCompare(g.RefreshHash, h) == 1:
		n, err = db.Exec(ctx, i.d, `UPDATE oauth_grants SET refresh_prev_hash = refresh_hash, refresh_hash = $2, refresh_replaced_at = $3, refresh_expires_at = $4, used_at = $3 WHERE id = $1 AND refresh_hash = $5`, g.ID, hashOf(next), at, at.Add(i.refreshTTL), h)
	case i.inGrace(g, h):
		n, err = db.Exec(ctx, i.d, `UPDATE oauth_grants SET refresh_prev_hash = NULL, refresh_hash = $2, refresh_replaced_at = $3, refresh_expires_at = $4, used_at = $3 WHERE id = $1 AND refresh_prev_hash = $5`, g.ID, hashOf(next), at, at.Add(i.refreshTTL), h)
	default:
		return "", 0, true, nil
	}

	if err != nil {
		return "", 0, false, fmt.Errorf("oauth: refresh: %w", err)
	}

	return next, n, false, nil
}

// inGrace reports whether h is the hash of the token g replaced last, and
// the grace since has not passed.
func (i *Issuer) inGrace(g grantRow, h []byte) bool {
	return subtle.ConstantTimeCompare(g.RefreshPrevHash, h) == 1 && i.grace > 0 && time.Since(*g.RefreshReplacedAt) <= i.grace
}

// newRefresh returns a new refresh token of grant: its ID and a random
// secret, sealed, so a reused token names its grant. Sealing cannot fail,
// as seal says.
func (i *Issuer) newRefresh(grant string) string {
	s, _ := i.sealer.Encrypt(purposeRefresh, []byte(grant+"."+rand.Text()+rand.Text()))

	return s
}

// grantOfRefresh returns the grant ID sealed in a refresh token, and false
// for a token this app did not seal.
func (i *Issuer) grantOfRefresh(token string) (string, bool) {
	b, err := i.sealer.Decrypt(purposeRefresh, token)
	id, _, _ := strings.Cut(string(b), ".")

	return id, err == nil
}

// grantByID returns grant id, and whether there is one.
func (i *Issuer) grantByID(ctx context.Context, id string) (grantRow, bool, error) {
	rows, err := db.Query[grantRow](ctx, i.d, `SELECT `+grantCols+` FROM oauth_grants WHERE id = $1`, id)
	if err != nil {
		return grantRow{}, false, fmt.Errorf("oauth: find grant: %w", err)
	}

	if len(rows) == 0 {
		return grantRow{}, false, nil
	}

	return rows[0], true, nil
}

// reused revokes g, whose code or refresh token was used again, and
// answers invalid_grant.
func (i *Issuer) reused(ctx context.Context, w http.ResponseWriter, g grantRow, reason string) error {
	// Revoke it; a grant gone already, such as one the user revoked in
	// between, gets no event.
	n, err := db.Exec(ctx, i.d, `DELETE FROM oauth_grants WHERE id = $1`, g.ID)
	if err != nil {
		return fmt.Errorf("oauth: revoke reused grant: %w", err)
	}

	if n > 0 {
		revoked(ctx, g.UserID, g.ID, reason)
	}

	return tokenError(w, http.StatusBadRequest, "invalid_grant")
}

// accessClaims are an access token's claims (RFC 9068, section 2.2).
type accessClaims struct {
	Iss      string `json:"iss"`
	Sub      string `json:"sub"`
	Aud      string `json:"aud"`
	Exp      int64  `json:"exp"`
	Iat      int64  `json:"iat"`
	Jti      string `json:"jti"`
	ClientID string `json:"client_id"`
	Scope    string `json:"scope"`
	Sid      string `json:"sid"`
}

// issue signs an access token of g with scopes and answers it with
// refresh (RFC 6749, section 5.1).
func (i *Issuer) issue(w http.ResponseWriter, g grantRow, scopes []string, refresh string) error {
	// Sign with the first key; the grant is the sid. An Ed25519 token of
	// these claims is far below jose.MaxToken.
	at := time.Now()
	scope := strings.Join(scopes, " ")
	k := i.keys[0]
	tok, _ := jose.Sign(k.priv, k.kid, "at+jwt", accessClaims{Iss: i.url, Sub: g.UserID, Aud: g.Resource, Exp: at.Add(i.accessTTL).Unix(), Iat: at.Unix(), Jti: rand.Text(), ClientID: g.ClientID, Scope: scope, Sid: g.ID})

	// Answer it, never cached.
	w.Header().Set("Cache-Control", "no-store")

	return web.JSON(w, map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": int64(i.accessTTL.Seconds()), "refresh_token": refresh, "scope": scope})
}

// revoke serves the revocation endpoint (RFC 7009): a refresh token of
// one of the client's grants revokes it; anything else, an access token
// included, is answered 200 and changes nothing.
func (i *Issuer) revoke(w http.ResponseWriter, r *http.Request) error {
	client, ok, err := i.clientOf(w, r)
	if !ok {
		return err
	}

	// A refresh token this app sealed, of a grant of this client, revokes
	// that grant whatever its age: the client may end its own grant. A
	// live token names reason user; an older one, refresh-reuse. A token
	// that does not open, or another client's, changes nothing, and a
	// grant gone already gets no event.
	ctx := r.Context()
	rt := r.PostForm.Get("token")
	id, _ := i.grantOfRefresh(rt)
	g, found, err := i.grantByID(ctx, id)
	if err != nil {
		return err
	}

	if found && g.ClientID == client {
		reason := "refresh-reuse"
		if h := hashOf(rt); subtle.ConstantTimeCompare(g.RefreshHash, h) == 1 || i.inGrace(g, h) {
			reason = "user"
		}

		n, err := db.Exec(ctx, i.d, `DELETE FROM oauth_grants WHERE id = $1`, g.ID)
		if err != nil {
			return fmt.Errorf("oauth: revoke: %w", err)
		}

		if n > 0 {
			revoked(ctx, g.UserID, g.ID, reason)
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	return nil
}

// The bounds on RFC 7591 registrations: at most maxRegistered clients,
// and one with no grant is pruned after registeredAge.
const (
	maxRegistered = 1000
	registeredAge = 30 * 24 * time.Hour
)

// errRegistryFull is a registration past maxRegistered.
var errRegistryFull = errors.New("oauth: too many registered clients")

// registrationRequest is an RFC 7591 registration request.
type registrationRequest struct {
	RedirectURIs []string `json:"redirect_uris"`
	ClientName   string   `json:"client_name"`
	AuthMethod   string   `json:"token_endpoint_auth_method"`
}

// register serves RFC 7591 registration, when on, at most registrations
// a minute per client address, keyed by ratelimit.ClientIP, which is the
// client address when the app sets WebProxies, else the peer.
func (i *Issuer) register(w http.ResponseWriter, r *http.Request) error {
	// Limit the address.
	ctx := r.Context()
	if allowed, _, err := i.registers.Allow(ctx, ratelimit.ClientIP(r)); err != nil || !allowed {
		return tokenError(w, http.StatusTooManyRequests, "slow_down")
	}

	// Read the request; the default method is client_secret_basic (RFC
	// 7591, section 2).
	var req registrationRequest
	if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, maxDoc), &req) != nil {
		return tokenError(w, http.StatusBadRequest, "invalid_client_metadata")
	}

	method := cmp.Or(req.AuthMethod, "client_secret_basic")
	switch {
	case !slices.Contains([]string{"none", "client_secret_basic", "client_secret_post"}, method):
		return tokenError(w, http.StatusBadRequest, "invalid_client_metadata")
	case !validRedirects(req.RedirectURIs):
		return tokenError(w, http.StatusBadRequest, "invalid_redirect_uri")
	case !validName(req.ClientName, true):
		return tokenError(w, http.StatusBadRequest, "invalid_client_metadata")
	}

	// In one transaction, prune registered clients unused for 30 days, at
	// the cap evict the oldest unused one, then add the client.
	spec := ClientSpec{Name: cmp.Or(req.ClientName, "unnamed client"), RedirectURIs: req.RedirectURIs, Confidential: method != "none"}
	var c Client
	var secret string
	err := i.d.Tx(ctx, func(tx *db.Tx) error {
		if _, err := db.Exec(ctx, tx, `DELETE FROM oauth_clients WHERE origin = 'register' AND created_at < $1 AND NOT EXISTS (SELECT 1 FROM oauth_grants WHERE oauth_grants.client_id = oauth_clients.id)`, now().Add(-registeredAge)); err != nil {
			return fmt.Errorf("oauth: prune registered clients: %w", err)
		}

		counts, err := db.Query[int64](ctx, tx, `SELECT COUNT(*) FROM oauth_clients WHERE origin = 'register'`)
		switch {
		case err != nil:
			return fmt.Errorf("oauth: count registered clients: %w", err)
		}

		// At the cap, make room by evicting the oldest registered client
		// with no grant that no consent can still be using: one older than
		// the consent page's and a code's lives. With none, refuse.
		if counts[0] >= maxRegistered {
			n, err := db.Exec(ctx, tx, `DELETE FROM oauth_clients WHERE id = (SELECT id FROM oauth_clients WHERE origin = 'register' AND created_at < $1 AND NOT EXISTS (SELECT 1 FROM oauth_grants WHERE oauth_grants.client_id = oauth_clients.id) ORDER BY created_at, id LIMIT 1)`, now().Add(-i.consentTTL-i.codeTTL))
			switch {
			case err != nil:
				return fmt.Errorf("oauth: evict a registered client: %w", err)
			case n == 0:
				return errRegistryFull
			}
		}

		c, secret, err = i.addClient(ctx, tx, spec, originRegister)

		return err
	})
	switch {
	case errors.Is(err, errRegistryFull):
		return tokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	case err != nil:
		return err
	}

	// Answer it, with the secret once.
	resp := map[string]any{"client_id": c.ID, "client_id_issued_at": time.Now().Unix(), "client_name": c.Name, "redirect_uris": c.RedirectURIs,
		"token_endpoint_auth_method": method, "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}}
	if secret != "" {
		resp["client_secret"], resp["client_secret_expires_at"] = secret, 0
	}

	w.Header().Set("Cache-Control", "no-store")

	return web.JSONStatus(w, http.StatusCreated, resp)
}

// hashOf returns the SHA-256 of s.
func hashOf(s string) []byte {
	sum := sha256.Sum256([]byte(s))

	return sum[:]
}

// hashHex returns the SHA-256 of s in hex, a cache key of fixed length.
func hashHex(s string) string { return hex.EncodeToString(hashOf(s)) }

// now returns the time as the tables keep it: UTC, to the microsecond.
func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// Client is a client the Issuer knows.
type Client struct {
	ID, Name, URI, Logo string
	RedirectURIs        []string
	Confidential        bool
}

// ClientSpec is what AddClient registers.
type ClientSpec struct {
	ID, Name     string
	RedirectURIs []string
	Confidential bool
}

// Consent is a checked authorization request, for the consent page.
type Consent struct {
	// Client is who asks; its Name and Logo come from the client and
	// prove nothing.
	Client Client
	// ClientHost is the host of a metadata-document client_id; the page
	// must show it beside Name. "" for a registered client.
	ClientHost string
	// RedirectHost is where the code goes; the page must show it.
	RedirectHost string
	// LocalOnly is set when every redirect URI is loopback: the page
	// should warn.
	LocalOnly bool
	// Resource is the URL the token will be for.
	Resource string
	// Scopes are the scopes asked for.
	Scopes []string
	// Form is the sealed request; post it back in FormField.
	Form string
}

// FormField is the form field the consent page posts Consent.Form in.
const FormField = "oauth_request"

// Grant is one client's access to a resource for a user.
type Grant struct {
	ID, User, ClientID, ClientName, Resource string
	Scopes                                   []string
	Created, Used                            time.Time
}
