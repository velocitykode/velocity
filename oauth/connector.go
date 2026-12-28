package oauth

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity"
	"go.vel.build/velocity/cache"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/noredirect"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/web"
)

// The fixed rules of the Connector.
const (
	// connectCookie carries a started connection to its Finish, fixed at
	// connectTTL; never the Issuer's start cookie.
	connectCookie = "__Host-oauth-connect"
	connectTTL    = 10 * time.Minute
	// purposeConnect, purposeToken and purposeRegistration seal the start
	// cookie, stored tokens and registration secrets.
	purposeConnect      = "oauth:connect"
	purposeToken        = "oauth:token"
	purposeRegistration = "oauth:registration"
	// leaseFor is how long one process may refresh a token alone: more
	// than the worst renew, three metadata URLs and a token call of
	// fetchTimeout each. leasePoll is how often another reads the row
	// while it waits.
	leaseFor  = 30 * time.Second
	leasePoll = 100 * time.Millisecond
	// serverSpace keeps authorization server metadata for serverAge.
	serverSpace = "oauth.servers"
	serverAge   = time.Hour
	// connectStarts is how many resource metadata fetches one owner's
	// starts may make a minute.
	connectStarts = 10
	// tokenLife is an access token's life when the server names none, and
	// minLife and maxLife bound the life a server names.
	tokenLife = time.Hour
	minLife   = time.Minute
	maxLife   = 30 * 24 * time.Hour
	// maxConnections is the most connections one owner keeps.
	maxConnections = 100
)

// The errors of the Connector.
var (
	// errNoClientAt is an authorization server this app has no client at.
	errNoClientAt = errors.New("oauth: no client at the authorization server: a document client needs a server that takes metadata documents and sends iss (RFC 9207); else Pair and Registered it, or turn on ConnectorRegistration")
	// errConnect is a callback whose start cookie is missing, broken,
	// expired, for another owner or another state.
	errConnect = problem.New(problem.Invalid, "oauth: the connection was not started in this browser, or has expired; start again")
	// errNoConnection is an owner with no connection to the resource.
	errNoConnection = problem.New(problem.NotFound, "oauth: no such connection")
	// errStarts is an owner past connectStarts.
	errStarts = problem.New(problem.TooManyRequests, "oauth: too many connections started; try again in a minute")
	// errPRM is protected resource metadata that does not decode, names
	// another resource or no authorization server (RFC 9728, section 3.3).
	errPRM = errors.New("oauth: the protected resource metadata does not decode, names another resource or no https authorization server")
	// errResource is a Start with no owner, or whose Resource is not a
	// canonical https URL.
	errResource = errors.New("oauth: Start needs an owner and a canonical https resource URL")
	// errTooManyConnections is a Finish past maxConnections for its owner.
	errTooManyConnections = problem.New(problem.Conflict, "oauth: too many connections; disconnect one first")
	// errScopes is a Start asking more than maxScopes valid scopes.
	errScopes = errors.New("oauth: Start asks for more than 32 scopes")
	// errNoBearer is a token endpoint's 200 with no Bearer token.
	errNoBearer = errors.New("oauth: the token endpoint answered no Bearer token")
)

// Connector gets and keeps tokens from other apps' authorization servers
// for this app's users.
type Connector struct {
	// redirect is the callback; metadataURL is this app's client_id at a
	// server that takes metadata documents, "" for none; name its
	// client_name.
	redirect, metadataURL, name string
	// early is how long before expiry a token is refreshed.
	early time.Duration
	// registration turns on the RFC 7591 fallback.
	registration bool
	// pairs maps a resource to its issuer; registered an issuer to the
	// client it gave this app.
	pairs      map[string]string
	registered map[string]registration
	// d holds the tables, checked at the server's start; sealer seals
	// tokens and the start cookie.
	d      *db.DB
	sealer *crypt.Keyring
	// client fetches, servers keeps server metadata, starts limits an
	// owner's starts.
	client  *httpclient.Client
	servers *cache.Space
	starts  *ratelimit.Limiter
	// log takes a failed revocation.
	log *log.Logger
	// refreshes coalesces each token's refresh in this process, and
	// registrations each issuer's RFC 7591 registration.
	refreshes, registrations flights
	// mu guards failures, when each issuer's metadata fetch last failed.
	mu       sync.Mutex
	failures map[string]time.Time
}

// The columns of each Connector table; the Connector reads them to check
// its tables, and connector-table to find tables the Connector did not make.
const (
	tokenColumns        = `SELECT owner, resource, issuer, client_id, scopes, access, "refresh", expires_at, lease_until, created_at, updated_at FROM oauth_tokens WHERE 1 = 0`
	registrationColumns = `SELECT issuer, client_id, secret, created_at FROM oauth_registrations WHERE 1 = 0`
)

// newConnector returns the Connector of cfg and o on app, or every setting
// that is wrong. It reads no table and fetches nothing.
func newConnector(app *velocity.App, cfg Config, o options) (*Connector, []error) {
	// Check the settings.
	var errs []error
	if !validRedirect(cfg.ConnectorRedirectURL) {
		errs = append(errs, config.Invalid("oauth", "ConnectorRedirectURL", cfg.ConnectorRedirectURL, "must be an https URL, or http on a loopback host, with no fragment"))
	}

	if u, ok := canonicalURL(cfg.ConnectorMetadataURL); cfg.ConnectorMetadataURL != "" && (!ok || u.Path == "") {
		errs = append(errs, config.Invalid("oauth", "ConnectorMetadataURL", cfg.ConnectorMetadataURL, "must be empty or a canonical https URL with a path"))
	}

	name := cmp.Or(cfg.ConnectorName, appName(app))
	if !validName(name, true) {
		errs = append(errs, config.Invalid("oauth", "ConnectorName", cfg.ConnectorName, "must be at most 100 bytes with no control character"))
	}

	if cfg.ConnectorRefresh <= 0 || cfg.ConnectorRefresh > time.Hour {
		errs = append(errs, config.Invalid("oauth", "ConnectorRefresh", cfg.ConnectorRefresh, "must be above zero and at most 1h"))
	}

	// Each Pair names a canonical resource and an issuer; each Registered
	// client is for an issuer some Pair names.
	for res, iss := range o.pairs {
		if _, ok := canonicalURL(res); !ok || !issuerURL(iss) {
			errs = append(errs, fmt.Errorf("oauth: Pair %q with %q needs a canonical https resource and an https issuer", res, iss))
		}
	}

	for iss, reg := range o.registered {
		if reg.id == "" || !slices.Contains(slices.Collect(maps.Values(o.pairs)), iss) {
			errs = append(errs, fmt.Errorf("oauth: Registered at %q needs a client ID and a Pair that names that issuer", iss))
		}
	}

	// It needs the database and the key, and fetches.
	if app.DB == nil {
		errs = append(errs, errors.New("oauth: the Connector needs the app's database: set DB_URL"))
	}

	if app.Keys == nil {
		errs = append(errs, errors.New("oauth: the Connector seals its tokens with app.Keys: set APP_KEY"))
	}

	errs = append(errs, fetcherNeeds(app, "Connector")...)
	if len(errs) > 0 {
		return nil, errs
	}

	// Build it; the limiter's settings are fixed and valid.
	starts, _ := ratelimit.New(ratelimit.Config{Name: "oauth-connect", Rate: connectStarts, Per: time.Minute, Burst: connectStarts}, app.RateLimits)

	return &Connector{
		redirect: cfg.ConnectorRedirectURL, metadataURL: cfg.ConnectorMetadataURL, name: name, early: cfg.ConnectorRefresh, registration: cfg.ConnectorRegistration,
		pairs: o.pairs, registered: o.registered, d: app.DB, sealer: app.Keys, client: app.HTTPClient, servers: app.Cache.Space(serverSpace), starts: starts, log: app.Log,
	}, nil
}

// appName returns the app's Name field, or "".
func appName(app *velocity.App) string {
	var n struct{ Name string }
	_ = appconfig.Read(app, "", &n)

	return n.Name
}

// IssuerUnconfirmed is the error Start returns when the resource names an
// authorization server no Pair gives it and the user has not confirmed it:
// the app shows both hosts and, on yes, calls Start again with
// Challenge.Issuer set to Issuer.
type IssuerUnconfirmed struct{ Resource, Issuer string }

// Error names both hosts.
func (e *IssuerUnconfirmed) Error() string {
	return "oauth: resource " + e.Resource + " names authorization server " + e.Issuer + ", which the user has not confirmed"
}

// clientDocument is the client ID metadata document this app serves.
type clientDocument struct {
	ClientID     string   `json:"client_id"`
	ClientName   string   `json:"client_name,omitzero"`
	RedirectURIs []string `json:"redirect_uris"`
	GrantTypes   []string `json:"grant_types"`
	Responses    []string `json:"response_types"`
	AuthMethod   string   `json:"token_endpoint_auth_method"`
}

// Mount serves the client ID metadata documents below ConnectorMetadataURL,
// one per issuer that has a started or stored flow, no auth.
func (c *Connector) Mount(router *web.Router) {
	// No document URL, no route.
	if c.metadataURL == "" {
		return
	}

	// Each issuer's own document below the URL, listing only that
	// issuer's callback. Nothing is served at the URL itself: no flow uses
	// it as a client_id, and a document there would list the shared
	// callback, which a server could send users to with it.
	u, _ := url.Parse(c.metadataURL)
	router.Handle("GET "+u.Path+"/{issuer}", func(w http.ResponseWriter, r *http.Request) error {
		// Only an issuer a Start kept the mark of, in any process on the
		// database: a document for any other would let a server send a
		// user to another with it.
		seg := r.PathValue("issuer")
		if len(seg) != segmentLen || strings.ContainsFunc(seg, func(r rune) bool { return r > 0x7f || !unreserved(byte(r)) || r == '.' || r == '~' }) {
			return errNoDocument
		}

		id := under(c.metadataURL, seg)
		issuers, err := db.Query[string](r.Context(), c.d, `SELECT issuer FROM oauth_registrations WHERE client_id = $1`, id)
		switch {
		case err != nil:
			return fmt.Errorf("oauth: find document mark: %w", err)
		case !slices.ContainsFunc(issuers, func(iss string) bool { return issuerSegment(iss) == seg }):
			return errNoDocument
		}

		return c.document(w, id, under(c.redirect, seg), "no-store")
	})
}

// errNoDocument is a document path no issuer's segment names.
var errNoDocument = problem.New(problem.NotFound, "oauth: no such client document")

// document writes the client ID metadata document id, whose one callback
// is redirect, with the Cache-Control cache.
func (c *Connector) document(w http.ResponseWriter, id, redirect, cache string) error {
	w.Header().Set("Cache-Control", cache)

	return web.JSON(w, clientDocument{ClientID: id, ClientName: c.name, RedirectURIs: []string{redirect}, GrantTypes: []string{"authorization_code", "refresh_token"}, Responses: []string{"code"}, AuthMethod: "none"})
}

// segmentLen is the length of an issuer's segment: base64url of 9 bytes.
const segmentLen = 12

// issuerSegment returns the path segment of issuer's own callback and
// client document: base64url of the first 9 bytes of its SHA-256.
func issuerSegment(issuer string) string {
	return base64.RawURLEncoding.EncodeToString(hashOf(issuer)[:9])
}

// under returns u with "/" and seg added to its path.
func under(u, seg string) string {
	p, _ := url.Parse(u)
	p.Path = strings.TrimSuffix(p.Path, "/") + "/" + seg

	return p.String()
}

// paired reports whether a Pair names issuer for resource. A paired issuer
// with the client Registered gave is trusted by the app's own settings: it
// keeps the configured callback, and a hostile one is the app's to remove.
func (c *Connector) paired(issuer, resource string) bool { return c.pairs[resource] == issuer }

// callback returns the redirect URI of a connect to resource at issuer:
// the configured one for a paired issuer with a Registered client, else
// the issuer's own below it, so a code one server issued never reaches
// another's flow (RFC 9700, section 4.4, mix-up).
func (c *Connector) callback(issuer, resource string) string {
	if _, ok := c.registered[issuer]; ok && c.paired(issuer, resource) {
		return c.redirect
	}

	return under(c.redirect, issuerSegment(issuer))
}

// documentFor returns this app's own client document URL for an issuer,
// below the configured one.
func (c *Connector) documentFor(issuer string) string {
	return under(c.metadataURL, issuerSegment(issuer))
}

// The bounds on the start cookie: the connects it waits for, and its
// value's length, which with its name and attributes stays under the 4096
// bytes browsers keep.
const (
	maxConnects  = 5
	maxCookieLen = 3800
)

// connectsOf returns the connects r's start cookie waits for that have not
// ended; none for a missing or broken cookie.
func (c *Connector) connectsOf(r *http.Request) []connectState {
	var p []connectState
	if ck, err := r.Cookie(connectCookie); err != nil || !unsealJSON(c.sealer, purposeConnect, ck.Value, &p) {
		return nil
	}

	at := time.Now().Unix()

	return slices.DeleteFunc(p, func(x connectState) bool { return at >= x.Expires })
}

// setConnects sets the start cookie to the last maxConnects of p, dropping
// the oldest while it is too long, or deletes it when none is left.
func (c *Connector) setConnects(w http.ResponseWriter, p []connectState) {
	// Keep the newest that fit.
	p = p[max(0, len(p)-maxConnects):]
	var value string
	for ; len(p) > 0; p = p[1:] {
		if value = sealJSON(c.sealer, purposeConnect, p); len(value) <= maxCookieLen {
			break
		}
	}

	// Set them, each with its own end; the cookie lives as long as the
	// newest.
	ck := &http.Cookie{Name: connectCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}
	if len(p) > 0 {
		ck.Value, ck.MaxAge = value, int(connectTTL.Seconds())
	}

	http.SetCookie(w, ck)
}

// connectState is one connect the start cookie waits for: what Finish
// needs, and what binds it to the browser and the owner.
type connectState struct {
	Owner    string   `json:"o"`
	State    string   `json:"s"`
	Verifier string   `json:"v"`
	Resource string   `json:"r"`
	Issuer   string   `json:"i"`
	ClientID string   `json:"c"`
	Scopes   []string `json:"sc"`
	Expires  int64    `json:"e"`
}

// Start sends the browser to the authorization server for owner, the
// signed-in user, to connect to the resource ch names. An authorization
// server that no Pair gives the resource, and that ch.Issuer does not
// confirm, returns *IssuerUnconfirmed before any redirect.
func (c *Connector) Start(w http.ResponseWriter, r *http.Request, owner string, ch Challenge) error {
	ctx := r.Context()

	// A canonical resource, an owner, within the owner's starts.
	if _, ok := canonicalURL(ch.Resource); !ok || owner == "" {
		return errResource
	}

	// Find the authorization server, its metadata and this app's client.
	issuer, scopes, err := c.issuerFor(ctx, owner, ch)
	if err != nil {
		return err
	}

	md, err := c.server(ctx, issuer)
	if err != nil {
		return err
	}

	id, err := c.clientAt(ctx, md, ch.Resource)
	if err != nil {
		return err
	}

	// Only valid scope tokens, and not too many: they ride in the cookie.
	if scopes = validOnly(scopes); len(scopes) > maxScopes {
		return errScopes
	}

	// Bind the flow to this browser, then go.
	st := connectState{
		Owner: owner, State: rand.Text(), Verifier: rand.Text() + rand.Text(), Resource: ch.Resource, Issuer: issuer, ClientID: id, Scopes: scopes,
		Expires: time.Now().Add(connectTTL).Unix(),
	}
	c.setConnects(w, append(c.connectsOf(r), st))
	q := url.Values{"response_type": {"code"}, "client_id": {id}, "redirect_uri": {c.callback(issuer, ch.Resource)}, "state": {st.State}, "code_challenge": {s256(st.Verifier)}, "code_challenge_method": {"S256"}, "resource": {ch.Resource}}
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}

	sep := "?"
	if strings.Contains(md.AuthorizationEndpoint, "?") {
		sep = "&"
	}

	http.Redirect(w, r, md.AuthorizationEndpoint+sep+q.Encode(), http.StatusFound)

	return nil
}

// issuerFor returns the authorization server for ch and the scopes to
// ask: the issuer Pair names for the resource, with no question; else the
// first the resource's metadata names, only when ch.Issuer confirms it.
func (c *Connector) issuerFor(ctx context.Context, owner string, ch Challenge) (string, []string, error) {
	// A paired resource goes to its issuer.
	if iss, ok := c.pairs[ch.Resource]; ok {
		return iss, ch.Scopes, nil
	}

	// Else read the resource's metadata: it must name the resource and an
	// https issuer.
	prm, err := c.resourceMetadata(ctx, owner, ch)
	if err != nil {
		return "", nil, err
	}

	if prm.Resource != ch.Resource || len(prm.AuthorizationServers) == 0 || !issuerURL(prm.AuthorizationServers[0]) {
		return "", nil, errPRM
	}

	// Go there only when the user confirmed that issuer.
	if ch.Issuer == "" || !slices.Contains(prm.AuthorizationServers, ch.Issuer) || !issuerURL(ch.Issuer) {
		return "", nil, &IssuerUnconfirmed{Resource: ch.Resource, Issuer: prm.AuthorizationServers[0]}
	}

	scopes := ch.Scopes
	if len(scopes) == 0 {
		scopes = prm.ScopesSupported
	}

	return ch.Issuer, scopes, nil
}

// resourceMetadata fetches the protected resource metadata ch names, or,
// with none, at the resource's well-known URL with the path inserted, then
// at the host's root (RFC 9728, section 3), at most connectStarts a minute
// for owner.
func (c *Connector) resourceMetadata(ctx context.Context, owner string, ch Challenge) (ResourceMetadata, error) {
	// The URLs to try, in order.
	urls := []string{ch.Metadata}
	if ch.Metadata == "" {
		u, _ := url.Parse(ch.Resource)
		urls = []string{wellKnown(u, resourceWellKnown), u.Scheme + "://" + u.Host + "/.well-known/" + resourceWellKnown}
	} else if !isHTTPS(ch.Metadata) {
		return ResourceMetadata{}, fmt.Errorf("%w: resource_metadata", ErrNotHTTPS)
	}

	// Within the owner's limit, take the first that answers; a 4xx moves
	// on.
	if allowed, _, err := c.starts.Allow(ctx, owner); err != nil || !allowed {
		return ResourceMetadata{}, errStarts
	}

	var err error
	for _, u := range slices.Compact(urls) {
		var b []byte
		b, err = fetch(ctx, c.client, u)
		if se, ok := errors.AsType[*statusError](err); ok && se.status < 500 {
			continue
		}

		if err != nil {
			return ResourceMetadata{}, err
		}

		var prm ResourceMetadata
		if json.Unmarshal(b, &prm) != nil {
			return ResourceMetadata{}, errPRM
		}

		return prm, nil
	}

	return ResourceMetadata{}, err
}

// server returns issuer's metadata, kept serverAge in the app's cache, and
// checked: PKCE S256 offered, https endpoints.
func (c *Connector) server(ctx context.Context, issuer string) (ServerMetadata, error) {
	// Fetch it on a miss, once across callers, past the caller's end.
	raw, err := cache.Remember(ctx, c.servers, hashHex(issuer), serverAge, cache.String, func(ctx context.Context) (string, error) {
		// Inside a minute of a failed fetch, answer that failure.
		if time.Since(c.failedAt(issuer)) < refetchEvery {
			return "", fmt.Errorf("%w: %s", errServerBackoff, issuer)
		}

		md, err := discover(context.WithoutCancel(ctx), c.client, issuer)
		if err != nil {
			c.failed(issuer)
		}

		b, _ := json.Marshal(md)

		return string(b), err
	})
	if err != nil {
		return ServerMetadata{}, err
	}

	// Check it.
	var md ServerMetadata
	_ = json.Unmarshal([]byte(raw), &md)
	switch {
	case !slices.Contains(md.CodeChallengeMethods, "S256"):
		return ServerMetadata{}, ErrNoPKCE
	case !isHTTPS(md.AuthorizationEndpoint) || !isHTTPS(md.TokenEndpoint):
		return ServerMetadata{}, fmt.Errorf("%w: endpoints of %s", ErrNotHTTPS, issuer)
	}

	return md, nil
}

// errServerBackoff is a metadata fetch inside a minute of a failed one.
var errServerBackoff = errors.New("oauth: the authorization server's metadata could not be fetched less than a minute ago")

// failedAt returns when issuer's metadata fetch last failed.
func (c *Connector) failedAt(issuer string) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.failures[issuer]
}

// failed notes a failed metadata fetch of issuer.
func (c *Connector) failed(issuer string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.failures == nil {
		c.failures = map[string]time.Time{}
	}

	c.failures[issuer] = time.Now()
}

// clientAt returns this app's client ID at md's server for resource: the
// Registered client, only with its Pair; else the metadata document; else
// an RFC 7591 registration, when on.
func (c *Connector) clientAt(ctx context.Context, md ServerMetadata, resource string) (string, error) {
	// A paired issuer with the client Registered gave uses it.
	paired := c.paired(md.Issuer, resource)
	if reg, ok := c.registered[md.Issuer]; ok && paired {
		return reg.id, nil
	}

	// Else what is kept for the issuer: a registration, or the mark of this
	// app's own document for it. A document client is only for a server
	// that sends iss, which Finish then requires (RFC 9207): a document is
	// public, so without iss another server could send a user to this one
	// with it. An issuer with a mark stays on its document: a server may
	// have kept the document, so the callback never moves to a
	// registration.
	rows, err := db.Query[registrationRow](ctx, c.d, `SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1`, md.Issuer)
	marked := c.marked(rows, md.Issuer)
	docOK := md.ClientIDMetadataDocument && c.metadataURL != "" && md.IssResponseParameter
	switch {
	case err != nil:
		return "", fmt.Errorf("oauth: find registration: %w", err)
	case len(rows) == 1 && !marked:
		return rows[0].ClientID, nil
	case marked && docOK:
		return c.documentFor(md.Issuer), nil
	case marked:
		return "", errDowngrade
	case docOK:
		return c.markDocument(ctx, md.Issuer)
	case c.registration && isHTTPS(md.RegistrationEndpoint):
		return c.dynamic(ctx, md)
	}

	return "", errNoClientAt
}

// errDowngrade is an issuer kept on this app's document client that no
// longer takes it on the same terms.
var errDowngrade = errors.New("oauth: this authorization server uses this app's client document, and no longer takes it as it did; connect it with Pair and Registered")

// markDocument keeps the mark of this app's own document for issuer, so
// the document route serves it from any process, and returns its URL.
func (c *Connector) markDocument(ctx context.Context, issuer string) (string, error) {
	doc := c.documentFor(issuer)
	if _, err := db.Exec(ctx, c.d, `INSERT INTO oauth_registrations (issuer, client_id, created_at) VALUES ($1, $2, $3) ON CONFLICT (issuer) DO NOTHING`, issuer, doc, now()); err != nil {
		return "", fmt.Errorf("oauth: keep document mark: %w", err)
	}

	return doc, nil
}

// marked reports whether rows hold a registration of issuer that is the
// mark of this app's document for it, not a client a server registered.
func (c *Connector) marked(rows []registrationRow, issuer string) bool {
	return len(rows) == 1 && c.metadataURL != "" && rows[0].ClientID == c.documentFor(issuer)
}

// registrationRow is a row of oauth_registrations.
type registrationRow struct {
	ClientID string  `db:"client_id"`
	Secret   *string `db:"secret"`
}

// registered7591 is an RFC 7591 registration's answer.
type registered7591 struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

// dynamic registers a client at md's server, which has none kept for this
// app, and returns the one kept per issuer (RFC 7591). The rows
// are not capped: there is one per issuer a user confirmed or a Pair
// names.
func (c *Connector) dynamic(ctx context.Context, md ServerMetadata) (string, error) {
	// Register one, once per issuer in this process: callers that come
	// meanwhile wait, each on its own ctx, and read the row it kept. Two
	// processes may still register at once; the first row kept wins, and
	// the other client stays unused at the server.
	if _, err := c.registrations.do(ctx, flightKey{kind: "register", issuer: md.Issuer}, func(ctx context.Context) (string, error) { return "", c.register(ctx, md) }); err != nil {
		return "", err
	}

	// Read it back, once.
	rows, err := db.Query[registrationRow](ctx, c.d, `SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1`, md.Issuer)
	switch {
	case err != nil:
		return "", fmt.Errorf("oauth: find registration: %w", err)
	case len(rows) == 1 && !c.marked(rows, md.Issuer):
		return rows[0].ClientID, nil
	}

	return "", errNoClientAt
}

// callbacksAt returns the callbacks a client registered at issuer lists:
// the issuer's own only.
func (c *Connector) callbacksAt(issuer string) []string {
	return []string{under(c.redirect, issuerSegment(issuer))}
}

// register registers a public client at md's server and keeps it, unless
// one is kept already (RFC 7591).
func (c *Connector) register(ctx context.Context, md ServerMetadata) error {
	// A registration kept meanwhile; a document's mark is not one.
	rows, err := db.Query[registrationRow](ctx, c.d, `SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1`, md.Issuer)
	switch {
	case err != nil:
		return fmt.Errorf("oauth: find registration: %w", err)
	case len(rows) == 1 && !c.marked(rows, md.Issuer):
		return nil
	}

	// Register a public client.
	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	req, _ := httpclient.NewJSON(noredirect.With(fctx), http.MethodPost, md.RegistrationEndpoint, map[string]any{
		"redirect_uris": c.callbacksAt(md.Issuer), "client_name": c.name, "token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	})
	got, err := httpclient.JSON[registered7591](c.client, req, httpclient.MaxBody(maxFetch))
	switch {
	case err != nil:
		return fmt.Errorf("oauth: register at %s: %w", md.Issuer, err)
	case got.ClientID == "", c.metadataURL != "" && (got.ClientID == c.metadataURL || strings.HasPrefix(got.ClientID, c.metadataURL+"/")):
		return fmt.Errorf("oauth: register at %s: %w", md.Issuer, errNoClientAt)
	}

	// Keep it; a row another process kept first wins, and a document's
	// mark is never replaced. A client_id at or below this app's document
	// URL was refused above, so no answer forges a mark.
	var secret *string
	if got.ClientSecret != "" {
		s := sealJSON(c.sealer, purposeRegistration, got.ClientSecret)
		secret = &s
	}

	if _, err := db.Exec(ctx, c.d, `INSERT INTO oauth_registrations (issuer, client_id, secret, created_at) VALUES ($1, $2, $3, $4) ON CONFLICT (issuer) DO NOTHING`, md.Issuer, got.ClientID, secret, now()); err != nil {
		return fmt.Errorf("oauth: keep registration: %w", err)
	}

	return nil
}

// secretFor returns the secret of client id at issuer: the Registered
// one, a kept registration's, or "" for a public client.
func (c *Connector) secretFor(ctx context.Context, issuer, id string) (config.Secret, error) {
	// The client Registered gave.
	if reg, ok := c.registered[issuer]; ok && reg.id == id {
		return reg.secret, nil
	}

	// A registration's, sealed.
	rows, err := db.Query[registrationRow](ctx, c.d, `SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1 AND client_id = $2`, issuer, id)
	if err != nil {
		return config.Secret{}, fmt.Errorf("oauth: find registration: %w", err)
	}

	var secret string
	if len(rows) == 1 && rows[0].Secret != nil {
		unsealJSON(c.sealer, purposeRegistration, *rows[0].Secret, &secret)
	}

	return config.NewSecret(secret), nil
}

// Finish handles the redirect back for owner: state, iss (RFC 9207), code
// with verifier and resource, then stores the tokens.
//
// An issuer no Pair names calls back below ConnectorRedirectURL, at its
// own one-segment path: route that path and the ones below it to the
// handler that calls Finish, such as GET /connect/cb and
// GET /connect/cb/{issuer}.
func (c *Connector) Finish(w http.ResponseWriter, r *http.Request, owner string) (Connection, error) {
	// The connect of this state, from the start cookie: this browser, this
	// owner, in time.
	ctx, q := r.Context(), r.URL.Query()
	pending := c.connectsOf(r)
	k := slices.IndexFunc(pending, func(p connectState) bool {
		return subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(p.State)) == 1
	})
	if k < 0 || pending[k].Owner != owner || owner == "" {
		return Connection{}, errConnect
	}

	// That connect is used up; the others still wait.
	st := pending[k]
	c.setConnects(w, slices.Delete(pending, k, k+1))

	// The callback must be the one this connect's issuer was given: a
	// code that arrives on another issuer's is another server's, and is
	// never redeemed here.
	redirect := c.callback(st.Issuer, st.Resource)
	if want, _ := url.Parse(redirect); r.URL.Path != want.Path {
		return Connection{}, fmt.Errorf("%w: the callback is not %s's", ErrIssuer, st.Issuer)
	}

	// The issuer's metadata, kept since Start; then the issuer that
	// answered (RFC 9207, section 2.4), then its answer.
	md, err := c.server(ctx, st.Issuer)
	if err != nil {
		return Connection{}, err
	}

	// A document client's server must send iss, whatever its metadata says
	// now.
	docClient := st.ClientID == c.documentFor(st.Issuer)
	switch iss := q.Get("iss"); {
	case iss != "" && iss != st.Issuer, iss == "" && (md.IssResponseParameter || docClient):
		return Connection{}, fmt.Errorf("%w: the callback's iss is not %s", ErrIssuer, st.Issuer)
	case q.Get("error") != "":
		return Connection{}, fmt.Errorf("oauth: %s answered %s", st.Issuer, q.Get("error"))
	}

	// Trade the code.
	secret, err := c.secretFor(ctx, st.Issuer, st.ClientID)
	if err != nil {
		return Connection{}, err
	}

	tr, err := c.tokenCall(ctx, md.TokenEndpoint, url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "redirect_uri": {redirect}, "code_verifier": {st.Verifier}, "resource": {st.Resource}}, st.ClientID, secret)
	if err != nil {
		return Connection{}, err
	}

	// A token for another resource is dropped, and revoked where possible.
	if !audienceOK(tr.Access, st.Resource) {
		c.revokeAt(ctx, md.RevocationEndpoint, tr, st.ClientID, secret)
		return Connection{}, ErrAudience
	}

	// Keep it, and tell the listeners.
	scopes := strings.Fields(tr.Scope)
	if len(scopes) == 0 {
		scopes = st.Scopes
	}

	conn, err := c.store(ctx, owner, st.Resource, st.Issuer, st.ClientID, scopes, tr)
	if err != nil {
		return Connection{}, err
	}

	if connected.On() {
		connected.Emit(ctx, Connected{Owner: owner, Resource: st.Resource, Issuer: st.Issuer})
	}

	return conn, nil
}

// tokenAnswer is a token endpoint's answer (RFC 6749, sections 5.1 and
// 5.2).
type tokenAnswer struct {
	Access    string `json:"access_token"`
	Type      string `json:"token_type"`
	ExpiresIn int64  `json:"expires_in"`
	Refresh   string `json:"refresh_token"`
	Scope     string `json:"scope"`
	Error     string `json:"error"`
}

// tokenRefused is a token endpoint's error answer.
type tokenRefused struct {
	status int
	code   string
}

// Error names the status and the code.
func (e *tokenRefused) Error() string {
	return fmt.Sprintf("oauth: the token endpoint answered %d %s", e.status, e.code)
}

// post posts form to endpoint as client id, with secret by Basic when it
// has one (RFC 6749, section 2.3.1), in fetchTimeout and at most maxFetch
// bytes. The caller closes the body.
func (c *Connector) post(ctx context.Context, endpoint string, form url.Values, id string, secret config.Secret) (*http.Response, context.CancelFunc, error) {
	// Name the client.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fetchTimeout)
	if secret == (config.Secret{}) {
		form.Set("client_id", id)
	}

	req, _ := http.NewRequestWithContext(noredirect.With(fctx), http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if secret != (config.Secret{}) {
		req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret.Reveal()))
	}

	// Send it.
	resp, err := c.client.Do(req, httpclient.MaxBody(maxFetch))
	if err != nil {
		cancel()
		return nil, nil, err
	}

	return resp, cancel, nil
}

// tokenCall posts form to the token endpoint and returns the tokens.
func (c *Connector) tokenCall(ctx context.Context, endpoint string, form url.Values, id string, secret config.Secret) (tokenAnswer, error) {
	// Send it.
	resp, cancel, err := c.post(ctx, endpoint, form, id, secret)
	if err != nil {
		return tokenAnswer{}, err
	}
	defer cancel()
	defer resp.Body.Close()

	// Read the answer.
	var tr tokenAnswer
	derr := json.UnmarshalRead(resp.Body, &tr)
	switch {
	case resp.StatusCode != http.StatusOK:
		return tokenAnswer{}, &tokenRefused{resp.StatusCode, tr.Error}
	case derr != nil || tr.Access == "" || !strings.EqualFold(tr.Type, "Bearer"):
		return tokenAnswer{}, errNoBearer
	}

	return tr, nil
}

// audienceOK reports whether access may go to resource: an opaque token
// may, and a JWT only when its payload reads and its aud names resource.
// The JWT is not checked further; the resource does that.
func audienceOK(access, resource string) bool {
	// A token of three parts is a JWT: its payload must be strict
	// base64url of a JSON object, as jose reads it. Any other is opaque.
	parts := strings.Split(access, ".")
	if len(parts) != 3 {
		return true
	}

	b, err := b64.DecodeString(parts[1])
	var claims struct {
		Aud jsontext.Value `json:"aud"`
	}
	if parts[1] == "" || strings.ContainsAny(parts[1], "\r\n") || err != nil || json.Unmarshal(b, &claims) != nil {
		return false
	}

	// aud is a string or a list of them.
	var one string
	var list []string
	if json.Unmarshal(claims.Aud, &one) == nil {
		list = []string{one}
	} else {
		_ = json.Unmarshal(claims.Aud, &list)
	}

	return slices.Contains(list, resource)
}

// revokeAt revokes tr's tokens at endpoint, where there is one (RFC 7009);
// a failure is a warning line.
func (c *Connector) revokeAt(ctx context.Context, endpoint string, tr tokenAnswer, id string, secret config.Secret) {
	if !isHTTPS(endpoint) {
		return
	}

	for _, tok := range []string{tr.Refresh, tr.Access} {
		if tok == "" {
			continue
		}

		resp, cancel, err := c.post(ctx, endpoint, url.Values{"token": {tok}}, id, secret)
		if err != nil {
			c.log.Warn(ctx, "oauth: revocation failed", "issuer_endpoint", endpoint)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			c.log.Warn(ctx, "oauth: revocation refused", "issuer_endpoint", endpoint, "status", resp.StatusCode)
		}

		resp.Body.Close()
		cancel()
	}
}

// tokenRow is a row of oauth_tokens.
type tokenRow struct {
	Owner     string     `db:"owner"`
	Resource  string     `db:"resource"`
	Issuer    string     `db:"issuer"`
	ClientID  string     `db:"client_id"`
	Scopes    string     `db:"scopes"`
	Access    string     `db:"access"`
	Refresh   *string    `db:"refresh"`
	ExpiresAt time.Time  `db:"expires_at"`
	Lease     *time.Time `db:"lease_until"`
	UpdatedAt time.Time  `db:"updated_at"`
}

// due reports whether a token that ends at expires, kept since kept, is to
// be refreshed now: within early of its end, or, for a token whose whole
// life is that short, at its end, so it is not refreshed on every call.
func (c *Connector) due(expires, kept time.Time) bool {
	left := time.Until(expires)

	return left <= 0 || left <= c.early && expires.Sub(kept) > c.early
}

// scopes returns the row's scopes.
func (t tokenRow) scopes() []string {
	var scopes []string
	_ = json.Unmarshal([]byte(t.Scopes), &scopes)

	return scopes
}

// connection returns the row as a Connection.
func (t tokenRow) connection() Connection {
	return Connection{Owner: t.Owner, Resource: t.Resource, Issuer: t.Issuer, ClientID: t.ClientID, Scopes: t.scopes(), Expires: t.ExpiresAt, Refreshable: t.Refresh != nil}
}

// expiry returns when tr's access token ends, counted from at: the life
// the server names, clamped to minLife..maxLife, or tokenLife for none.
func expiry(at time.Time, tr tokenAnswer) time.Time {
	if tr.ExpiresIn > 0 {
		return at.Add(min(max(time.Duration(tr.ExpiresIn)*time.Second, minLife), maxLife))
	}

	return at.Add(tokenLife)
}

// store keeps tr as owner's new connection to resource, sealed, with no
// lease, replacing any before it. Only Finish stores: a refresh updates
// the row it leased, and never inserts one.
func (c *Connector) store(ctx context.Context, owner, resource, issuer, id string, scopes []string, tr tokenAnswer) (Connection, error) {
	// Seal what came.
	at := now()
	expires := expiry(at, tr)
	var refresh *string
	if tr.Refresh != "" {
		s := sealJSON(c.sealer, purposeToken, tr.Refresh)
		refresh = &s
	}

	// Refuse a new connection past the owner's cap.
	counts, err := db.Query[int64](ctx, c.d, `SELECT COUNT(*) FROM oauth_tokens WHERE owner = $1 AND resource <> $2`, owner, resource)
	switch {
	case err != nil:
		return Connection{}, fmt.Errorf("oauth: count connections: %w", err)
	case counts[0] >= maxConnections:
		return Connection{}, errTooManyConnections
	}

	// Insert, or replace the owner's tokens for the resource.
	granted, _ := json.Marshal(slices.Concat([]string{}, scopes))
	if _, err := db.Exec(ctx, c.d, `INSERT INTO oauth_tokens (owner, resource, issuer, client_id, scopes, access, refresh, expires_at, lease_until, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULL, $9, $9)
ON CONFLICT (owner, resource) DO UPDATE SET issuer = excluded.issuer, client_id = excluded.client_id, scopes = excluded.scopes, access = excluded.access, refresh = excluded.refresh, expires_at = excluded.expires_at, lease_until = NULL, updated_at = excluded.updated_at`,
		owner, resource, issuer, id, string(granted), sealJSON(c.sealer, purposeToken, tr.Access), refresh, expires, at); err != nil {
		return Connection{}, fmt.Errorf("oauth: keep tokens: %w", err)
	}

	return tokenRow{Owner: owner, Resource: resource, Issuer: issuer, ClientID: id, Scopes: string(granted), Refresh: refresh, ExpiresAt: expires}.connection(), nil
}

// row returns owner's tokens for resource, and whether there are any.
func (c *Connector) row(ctx context.Context, owner, resource string) (tokenRow, bool, error) {
	rows, err := db.Query[tokenRow](ctx, c.d, `SELECT owner, resource, issuer, client_id, scopes, access, "refresh", expires_at, lease_until, updated_at FROM oauth_tokens WHERE owner = $1 AND resource = $2`, owner, resource)
	if err != nil {
		return tokenRow{}, false, fmt.Errorf("oauth: find tokens: %w", err)
	}

	if len(rows) == 0 {
		return tokenRow{}, false, nil
	}

	return rows[0], true, nil
}

// Connections returns owner's connections.
func (c *Connector) Connections(ctx context.Context, owner string) ([]Connection, error) {
	// Read the owner's rows.
	rows, err := db.Query[tokenRow](ctx, c.d, `SELECT owner, resource, issuer, client_id, scopes, access, "refresh", expires_at, lease_until, updated_at FROM oauth_tokens WHERE owner = $1 ORDER BY resource`, owner)
	if err != nil {
		return nil, fmt.Errorf("oauth: connections: %w", err)
	}

	conns := make([]Connection, len(rows))
	for n, t := range rows {
		conns[n] = t.connection()
	}

	return conns, nil
}

// Disconnect deletes owner's connection to resource, revoking its tokens
// where the server has a revocation endpoint.
func (c *Connector) Disconnect(ctx context.Context, owner, resource string) error {
	// Find it, then delete it.
	t, found, err := c.row(ctx, owner, resource)
	switch {
	case err != nil:
		return err
	case !found:
		return errNoConnection
	}

	n, err := db.Exec(ctx, c.d, `DELETE FROM oauth_tokens WHERE owner = $1 AND resource = $2`, owner, resource)
	switch {
	case err != nil:
		return fmt.Errorf("oauth: disconnect: %w", err)
	case n == 0:
		return errNoConnection
	}

	// Revoke at the issuer, best effort, and tell the listeners.
	if md, err := c.server(ctx, t.Issuer); err == nil {
		secret, _ := c.secretFor(ctx, t.Issuer, t.ClientID)
		c.revokeAt(ctx, md.RevocationEndpoint, c.opened(t), t.ClientID, secret)
	} else {
		c.log.Warn(ctx, "oauth: tokens not revoked: no metadata", "issuer", t.Issuer)
	}

	if disconnected.On() {
		disconnected.Emit(ctx, Disconnected{Owner: owner, Resource: resource, Issuer: t.Issuer})
	}

	return nil
}

// opened returns the row's tokens, unsealed.
func (c *Connector) opened(t tokenRow) tokenAnswer {
	var tr tokenAnswer
	unsealJSON(c.sealer, purposeToken, t.Access, &tr.Access)
	if t.Refresh != nil {
		unsealJSON(c.sealer, purposeToken, *t.Refresh, &tr.Refresh)
	}

	return tr
}

// Source returns the token source of owner's connection to resource.
func (c *Connector) Source(owner, resource string) Source {
	return &userSource{c: c, owner: owner, resource: resource}
}

// Service returns a token source that acts as this app itself, with the
// client credentials grant and the secret Registered gave.
func (c *Connector) Service(resource string, scopes ...string) Source {
	return &serviceSource{c: c, resource: resource, scopes: slices.Clone(scopes)}
}

// Connection is one user's tokens for one resource.
type Connection struct {
	Owner, Resource, Issuer, ClientID string
	Scopes                            []string
	Expires                           time.Time
	Refreshable                       bool
}

// sealJSON encodes v as JSON and seals it for purpose with k. It cannot
// fail: the keyring is the app's, the purposes are set, and v is bounded
// far below what crypt takes.
func sealJSON(k *crypt.Keyring, purpose string, v any) string {
	b, _ := json.Marshal(v)
	s, _ := k.Encrypt(purpose, b)

	return s
}

// unsealJSON opens s, sealed for purpose with k, into v; any failure is
// false.
func unsealJSON(k *crypt.Keyring, purpose, s string, v any) bool {
	b, err := k.Decrypt(purpose, s)

	return err == nil && json.Unmarshal(b, v) == nil
}

// flights runs one fn per key at a time: the first caller runs it, on a
// context its end does not cancel; callers that come meanwhile wait, each
// on its own ctx, and share its result.
type flights struct {
	mu sync.Mutex
	m  map[flightKey]*flight
}

// flightKey names one flights run: its kind, and what it is for.
type flightKey struct {
	kind, owner, resource, issuer, scopes string
}

// flight is one run of a flights fn.
type flight struct {
	done chan struct{}
	v    string
	err  error
}

// do runs fn for key, or waits for the run in progress.
func (f *flights) do(ctx context.Context, key flightKey, fn func(ctx context.Context) (string, error)) (v string, err error) {
	// Join a run in progress.
	f.mu.Lock()
	if fl, ok := f.m[key]; ok {
		f.mu.Unlock()
		select {
		case <-fl.done:
			return fl.v, fl.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	if f.m == nil {
		f.m = map[flightKey]*flight{}
	}

	fl := &flight{done: make(chan struct{})}
	f.m[key] = fl
	f.mu.Unlock()

	// Run it, then let the others read the result; a panic is their error
	// too, and the next caller runs fn again.
	defer func() {
		if p := recover(); p != nil {
			fl.v, fl.err = "", fmt.Errorf("oauth: a shared fetch panicked: %v", p)
		}

		f.mu.Lock()
		delete(f.m, key)
		f.mu.Unlock()
		close(fl.done)
		v, err = fl.v, fl.err
	}()

	fl.v, fl.err = fn(context.WithoutCancel(ctx))

	return fl.v, fl.err
}
