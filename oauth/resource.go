package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/cache"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/httphead"
	"go.vel.build/velocity/internal/jose"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/web"
)

// The fixed rules of the Resource.
const (
	// leeway is the clock skew allowed on exp, nbf and iat.
	leeway = 30 * time.Second
	// refetchEvery is how often an unknown kid may fetch an issuer's keys
	// again.
	refetchEvery = time.Minute
	// metadataMaxAge is the Cache-Control of the protected resource
	// metadata.
	metadataMaxAge = "max-age=3600"
	// keySpace is the cache space of fetched key sets.
	keySpace = "oauth.jwks"
)

// algs are the algorithms a token may be signed with (RFC 8725, section
// 3.1).
var algs = []string{jose.EdDSA, jose.RS256, jose.ES256}

// accessTypes are the typ values an access token may carry (RFC 9068,
// section 4): a token of another type, such as an ID token, is refused.
var accessTypes = []string{"at+jwt", "application/at+jwt"}

// The reasons Identify refuses a token. Each wraps auth.ErrNoUser.
var (
	errNoToken   = fmt.Errorf("oauth: %w", auth.ErrNoUser)
	errNotJWT    = fmt.Errorf("oauth: %w: not a JWT", auth.ErrNoUser)
	errMalformed = fmt.Errorf("oauth: %w: malformed token", auth.ErrNoUser)
	errSignature = fmt.Errorf("oauth: %w: bad signature", auth.ErrNoUser)
	errNotOurs   = fmt.Errorf("oauth: %w: not a token of a known issuer", auth.ErrNoUser)
	errAudience  = fmt.Errorf("oauth: %w: wrong audience", auth.ErrNoUser)
	errExpired   = fmt.Errorf("oauth: %w: token expired or not valid yet", auth.ErrNoUser)
	errUnmapped  = fmt.Errorf("oauth: %w: no user for the token", auth.ErrNoUser)
)

// reasons names each refusal in AccessRefused.
var reasons = map[error]string{
	errMalformed: "malformed",
	errSignature: "signature",
	errAudience:  "audience",
	errExpired:   "expired",
	errUnmapped:  "unmapped",
}

// refusals maps each jose refusal to Identify's; any other is malformed.
var refusals = []struct{ from, to error }{
	{jose.ErrSignature, errSignature},
	{jose.ErrAudience, errAudience},
	{jose.ErrExpired, errExpired},
	{jose.ErrNotYet, errExpired},
}

// errUnavailable is the 503 of an issuer whose keys cannot be fetched and
// are not kept.
var errUnavailable = problem.New(problem.Unavailable, "oauth: the authorization server's keys cannot be fetched")

// Resource checks access tokens for this app's routes; it is an
// auth.Identifier.
type Resource struct {
	// url is the canonical resource URL, the audience every token names.
	url string
	// home is ResourceIssuer.
	home string
	// scopes and name are advertised in the metadata.
	scopes []string
	name   string
	// path is where Mount serves the metadata, and challenge the 401's
	// WWW-Authenticate.
	path, challenge string
	// issuers are the issuers whose tokens it takes.
	issuers map[string]*trust
	// implies maps a scope to the scopes it holds too.
	implies map[string][]string
}

// trust is how the Resource takes one issuer's tokens.
type trust struct {
	// mapper turns a token into a user ID; nil for the home issuer, whose
	// subject is the user ID.
	mapper Mapper
	// local is set for the in-process Issuer, whose grants Live can check.
	local bool
	// keys returns the keys that may have signed a token with header kid.
	keys func(ctx context.Context, kid string) ([]jose.Key, error)
}

// newResource returns the Resource of cfg and o, or every setting that is
// wrong.
func newResource(app *velocity.App, cfg Config, o options, issuer *Issuer) (*Resource, []error) {
	// Check the settings.
	var errs []error
	u, ok := canonicalURL(cfg.ResourceURL)
	if !ok {
		errs = append(errs, config.Invalid("oauth", "ResourceURL", cfg.ResourceURL, "must be a canonical https URL: lower-case host, no default port, user, query, fragment or trailing slash, a path of letters, digits and -._~/"))
	}

	if !issuerURL(cfg.ResourceIssuer) {
		errs = append(errs, config.Invalid("oauth", "ResourceIssuer", cfg.ResourceIssuer, "must be an https URL with no query or fragment"))
	}

	if !validScopes(cfg.ResourceScopes) {
		errs = append(errs, config.Invalid("oauth", "ResourceScopes", cfg.ResourceScopes, "must be at most 32 scopes, each 1 to 128 visible ASCII characters other than \" and \\, none twice"))
	}

	if strings.ContainsFunc(cfg.ResourceName, isControl) {
		errs = append(errs, config.Invalid("oauth", "ResourceName", cfg.ResourceName, "must not hold a control character"))
	}

	if cfg.ResourceKeysTTL <= 0 {
		errs = append(errs, config.Invalid("oauth", "ResourceKeysTTL", cfg.ResourceKeysTTL, "must be above zero"))
	}

	if o.federated[cfg.ResourceIssuer] != nil {
		errs = append(errs, fmt.Errorf("oauth: Federate names ResourceIssuer %q, whose subjects are users already", cfg.ResourceIssuer))
	}

	// The keys are fetched through the app's client and kept in its cache.
	errs = append(errs, fetcherNeeds(app, "Resource")...)
	if len(errs) > 0 {
		return nil, errs
	}

	// Trust the home issuer, in process when it is this app's Issuer, and
	// each federated one, each with its keys.
	keys := keyFetcher{client: app.HTTPClient, space: app.Cache.Space(keySpace), limit: keyLimiter(app), ttl: cfg.ResourceKeysTTL}
	issuers := map[string]*trust{cfg.ResourceIssuer: {keys: keys.of(cfg.ResourceIssuer).keys}}
	if issuer != nil && issuer.url == cfg.ResourceIssuer {
		issuers[cfg.ResourceIssuer] = &trust{local: true, keys: issuer.verifyKeys}
	}

	for iss, m := range o.federated {
		issuers[iss] = &trust{mapper: m, keys: keys.of(iss).keys}
	}

	// Build the metadata URL and the challenge that names it.
	meta := wellKnown(u, resourceWellKnown)
	challenge := `Bearer resource_metadata="` + meta + `"`
	if len(cfg.ResourceScopes) > 0 {
		challenge += `, scope="` + strings.Join(cfg.ResourceScopes, " ") + `"`
	}

	r := &Resource{
		url:       cfg.ResourceURL,
		home:      cfg.ResourceIssuer,
		scopes:    slices.Clone(cfg.ResourceScopes),
		name:      cfg.ResourceName,
		path:      strings.TrimPrefix(meta, u.Scheme+"://"+u.Host),
		challenge: challenge,
		issuers:   issuers,
		implies:   o.implies,
	}

	return r, nil
}

// fetcherNeeds returns an error for each service app lacks that role, a
// role that fetches remote documents, needs: the client, the cache and the
// rate limits. Open calls it only with an app, since a nil one turns no
// role on.
func fetcherNeeds(app *velocity.App, role string) []error {
	var errs []error
	if app.HTTPClient == nil {
		errs = append(errs, errors.New("oauth: the "+role+" needs app.HTTPClient to fetch"))
	}

	if app.Cache == nil {
		errs = append(errs, config.Invalid("cache", "Driver", "", "must be set: the oauth "+role+" keeps what it fetches in app.Cache; add CacheDriver to the config, set CACHE_DRIVER and import the driver's package"))
	}

	if app.RateLimits == nil {
		errs = append(errs, config.Invalid("ratelimit", "Driver", "", "must be set: the oauth "+role+" limits its fetches in app.RateLimits"))
	}

	return errs
}

// canonicalURL returns s parsed when it is a canonical resource URL: https,
// a lower-case host without the default port, no user, query, fragment or
// trailing slash, and a path of letters, digits and -._~/ only, written as
// url.URL writes it.
func canonicalURL(s string) (*url.URL, bool) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Host != strings.ToLower(u.Host) || u.Port() == "443" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(u.Path, "/") || u.Path != "" && path.Clean(u.Path) != u.Path || u.String() != s {
		return nil, false
	}

	for _, c := range []byte(u.Path) {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-._~/", c) >= 0) {
			return nil, false
		}
	}

	return u, true
}

// isControl reports whether r is a control character.
func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// Metadata returns the protected resource metadata.
func (r *Resource) Metadata() ResourceMetadata {
	return ResourceMetadata{
		Resource:             r.url,
		AuthorizationServers: []string{r.home},
		ScopesSupported:      slices.Clone(r.scopes),
		BearerMethods:        slices.Clone(bearerOnly),
		ResourceName:         r.name,
	}
}

// Mount serves the metadata at the resource's well-known URL on router,
// with no auth: a client reads it before it has a token.
func (r *Resource) Mount(router *web.Router) {
	router.Handle("GET "+r.path, func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Cache-Control", metadataMaxAge)

		return web.JSON(w, r.Metadata())
	})
}

// Challenge returns the Bearer challenge with resource_metadata and the
// advertised scopes (RFC 9728, section 5.1).
func (r *Resource) Challenge() string { return r.challenge }

// Authenticate returns the user of the request's token.
func (r *Resource) Authenticate(req *http.Request) (string, error) {
	id, err := r.Identify(req)

	return id.User, err
}

// Identify checks the request's Bearer token: signature, issuer, audience
// equal to the resource URL, expiry. Its user is the subject of a
// ResourceIssuer token, or what Federate's mapper returns for another
// issuer; its caller an agent named by the client ID acting for that user,
// via oauth:<grant> when the token names its grant; its detail an Access;
// its scopes the token's with what they imply. A token that is not a JWT of
// a known issuer wraps auth.ErrNoUser, so auth.First tries the next driver.
func (r *Resource) Identify(req *http.Request) (auth.Identity, error) {
	// Take the Bearer token; none is no user and no event.
	token, _, ok := httphead.Bearer(req.Header)
	if !ok {
		return auth.Identity{}, errNoToken
	}

	// A token that is not a JWT, or names no issuer this Resource takes,
	// is another driver's, and gets no event.
	ctx := req.Context()
	head, err := jose.Peek(token)
	if err != nil {
		return auth.Identity{}, errNotJWT
	}

	t, known := r.issuers[head.Issuer]
	if !known {
		return auth.Identity{}, errNotOurs
	}

	// Refuse by shape before any fetch: an allowed alg.
	if !slices.Contains(algs, head.Alg) {
		return auth.Identity{}, r.refuse(ctx, head.Issuer, "", errMalformed)
	}

	// Check the signature, then the claims. Keys that cannot be fetched
	// fail the request with 503, not 401.
	c, err := jose.Verify(token, jose.Rules{
		Keys:     func(kid string) ([]jose.Key, error) { return t.keys(ctx, kid) },
		Types:    accessTypes,
		Issuer:   head.Issuer,
		Audience: r.url,
		Leeway:   leeway,
		Access:   true,
	})
	if err != nil && !errors.Is(err, jose.ErrToken) {
		return auth.Identity{}, err
	}

	if err != nil {
		return auth.Identity{}, r.refuse(ctx, head.Issuer, "", refusalOf(err))
	}

	// An access token names its client (RFC 9068, section 2.2).
	if c.ClientID == "" {
		return auth.Identity{}, r.refuse(ctx, c.Issuer, "", errMalformed)
	}

	// Name the user: the home issuer's subject, or what the mapper says.
	a := Access{Issuer: c.Issuer, Subject: c.Subject, ClientID: c.ClientID, Scopes: strings.Fields(c.Scope), Expires: c.Expiry, ID: c.ID, Grant: c.Grant}
	user := c.Subject
	if t.mapper != nil {
		if user, err = t.mapper(ctx, a); err != nil || user == "" {
			return auth.Identity{}, r.refuse(ctx, c.Issuer, c.ClientID, errUnmapped)
		}
	}

	// Name the caller: only the in-process Issuer's grants can be checked
	// live, so only its tokens name theirs.
	via := "oauth"
	if t.local && c.Grant != "" {
		via += ":" + c.Grant
	}

	caller := auth.Caller{Kind: auth.KindAgent, ID: c.ClientID, For: user, Via: via}

	return auth.Identity{User: user, Caller: caller, Detail: a, Scopes: r.imply(a.Scopes)}, nil
}

// refusalOf returns Identify's refusal for err, a jose refusal.
func refusalOf(err error) error {
	out := errMalformed
	for _, m := range refusals {
		if errors.Is(err, m.from) {
			out = m.to
			break
		}
	}

	return out
}

// refuse emits AccessRefused for a token of issuer and client, and returns
// err.
func (r *Resource) refuse(ctx context.Context, issuer, client string, err error) error {
	if accessRefused.On() {
		accessRefused.Emit(ctx, AccessRefused{Issuer: issuer, ClientID: client, Reason: reasons[err]})
	}

	return err
}

// imply returns scopes with every scope they imply, each once, in order.
func (r *Resource) imply(scopes []string) []string {
	out := slices.Clone(scopes)
	for i := 0; i < len(out); i++ {
		for _, s := range r.implies[out[i]] {
			if !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}

	return out
}

// keySet fetches and keeps one issuer's signing keys: in the app's cache
// for the keys' TTL, shared by every process on it, and parsed in this one.
type keySet struct {
	// keyFetcher fetches, keeps and limits; key names the issuer in its
	// space, and issuer is whose keys they are.
	keyFetcher
	key, issuer string
	// mu guards fetched, failed, flight, raw and parsed.
	mu sync.Mutex
	// fetched is when this process last fetched the keys, failed when a
	// fetch last failed, and flight the refetch that runs, or nil.
	fetched, failed time.Time
	flight          *refetch
	// raw is the last key set parsed, and parsed its keys.
	raw    string
	parsed []jose.Key
}

// keyFetches is how many key fetches one issuer gets a minute, across the
// processes on the app's rate limit store.
const keyFetches = 10

// keyLimiter returns the limiter of key fetches on app's store; its
// settings are fixed and valid.
func keyLimiter(app *velocity.App) *ratelimit.Limiter {
	l, _ := ratelimit.New(ratelimit.Config{Name: "oauth-keys", Rate: keyFetches, Per: time.Minute, Burst: keyFetches}, app.RateLimits)

	return l
}

// keyFetcher is what every issuer's key set shares: the client fetches,
// the space keeps for ttl, the limiter bounds each issuer's fetches.
type keyFetcher struct {
	client *httpclient.Client
	space  *cache.Space
	limit  *ratelimit.Limiter
	ttl    time.Duration
}

// of returns the key set of issuer.
func (f keyFetcher) of(issuer string) *keySet {
	sum := sha256.Sum256([]byte(issuer))

	return &keySet{keyFetcher: f, key: hex.EncodeToString(sum[:]), issuer: issuer}
}

// keys returns the keys named kid, every key for "". An unknown kid
// fetches the keys again, at most once a refetchEvery; a failed refetch
// keeps the kept keys. Keys neither kept nor fetched are the 503 error.
func (s *keySet) keys(ctx context.Context, kid string) ([]jose.Key, error) {
	// Take the kept keys, fetching them on a miss.
	raw, err := cache.Remember(ctx, s.space, s.key, s.ttl, cache.String, s.fetch)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUnavailable, err)
	}

	found := match(s.parse(raw), kid)
	if len(found) > 0 || kid == "" {
		return found, nil
	}

	// Fetch them again for an unknown kid; a refetch that is not due or
	// fails leaves the kid unknown.
	if raw, err = s.again(ctx); err != nil {
		return nil, nil
	}

	return match(s.parse(raw), kid), nil
}

// refetch is one fetch of the keys for an unknown kid, which callers that
// come while it runs wait for.
type refetch struct {
	// done is closed when raw and err are set.
	done chan struct{}
	raw  string
	err  error
}

// errNotDue is a refetch inside refetchEvery of the last fetch.
var errNotDue = errors.New("oauth: keys fetched less than a minute ago")

// again fetches the keys for an unknown kid, at most once a refetchEvery,
// and keeps them when they come. The first caller fetches, on a context
// its end does not cancel, so a caller that leaves cannot waste the
// minute's refetch; callers that come meanwhile wait, each on its own ctx.
func (s *keySet) again(ctx context.Context) (string, error) {
	// Wait for a refetch that runs, or refuse one that is not due.
	s.mu.Lock()
	if f := s.flight; f != nil {
		s.mu.Unlock()
		select {
		case <-f.done:
			return f.raw, f.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	if time.Since(s.fetched) < refetchEvery {
		s.mu.Unlock()
		return "", errNotDue
	}

	f := &refetch{done: make(chan struct{})}
	s.flight = f
	s.mu.Unlock()

	// Fetch, keep what came, then let the waiters read it.
	f.raw, f.err = s.fetch(ctx)
	if f.err == nil {
		_ = s.space.Set(context.WithoutCancel(ctx), s.key, []byte(f.raw), s.ttl)
	}

	s.mu.Lock()
	s.flight = nil
	s.mu.Unlock()
	close(f.done)

	return f.raw, f.err
}

// fetch fetches the issuer's metadata, then its key set, and returns the
// key set once it parses. It runs on ctx's values but not its end: each
// request has its own time bound.
func (s *keySet) fetch(ctx context.Context) (string, error) {
	// Refuse inside a minute of a failed fetch, so an authorization server
	// that is down costs one round a minute, not one a request.
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	if time.Since(s.failed) < refetchEvery {
		s.mu.Unlock()
		return "", errBackoff
	}

	s.fetched = time.Now()
	s.mu.Unlock()

	// Count the fetch against the issuer's rate, then run it; a failure
	// starts the back-off.
	if allowed, _, err := s.limit.Allow(ctx, s.key); err != nil || !allowed {
		return "", errKeyRate
	}

	raw, err := s.download(ctx)
	if err != nil {
		s.mu.Lock()
		s.failed = time.Now()
		s.mu.Unlock()
	}

	return raw, err
}

// The key fetches fetch refuses to start.
var (
	// errBackoff is a fetch inside a minute of a failed one.
	errBackoff = errors.New("oauth: the last key fetch failed less than a minute ago")
	// errKeyRate is a fetch past the issuer's rate.
	errKeyRate = errors.New("oauth: too many key fetches for this issuer")
)

// download fetches the issuer's metadata, then its key set, and returns
// the key set once it parses.
func (s *keySet) download(ctx context.Context) (string, error) {
	// Find the key set's URL.
	md, err := discover(ctx, s.client, s.issuer)
	if err != nil {
		return "", err
	}

	if !isHTTPS(md.JWKSURI) {
		return "", fmt.Errorf("%w: jwks_uri of %s", ErrNotHTTPS, s.issuer)
	}

	// Fetch it and check it parses.
	b, err := fetch(ctx, s.client, md.JWKSURI)
	if err != nil {
		return "", err
	}

	if _, err := parseJWKS(b); err != nil {
		return "", fmt.Errorf("%w of %s", err, s.issuer)
	}

	return string(b), nil
}

// parse returns the keys of raw, parsing only a key set it has not seen
// last. A key set that does not parse has no keys.
func (s *keySet) parse(raw string) []jose.Key {
	s.mu.Lock()
	defer s.mu.Unlock()

	if raw != s.raw {
		s.parsed, _ = parseJWKS([]byte(raw))
		s.raw = raw
	}

	return s.parsed
}

// match returns the keys of ks named kid, or all of them for "".
func match(ks []jose.Key, kid string) []jose.Key {
	if kid == "" {
		return ks
	}

	var out []jose.Key
	for _, k := range ks {
		if k.ID == kid {
			out = append(out, k)
		}
	}

	return out
}

// errJWKS is a key set that does not decode.
var errJWKS = errors.New("oauth: the key set does not decode")

// jwk is one key of a key set (RFC 7517, section 4; RFC 7518, section 6;
// RFC 8037, section 2).
type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// parseJWKS returns the signing keys of a key set it can use: Ed25519,
// RSA of at least 2048 bits and P-256. Any other key is skipped.
func parseJWKS(b []byte) ([]jose.Key, error) {
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(b, &set); err != nil {
		return nil, errJWKS
	}

	var keys []jose.Key
	for _, k := range set.Keys {
		if key, ok := k.key(); ok {
			keys = append(keys, key)
		}
	}

	return keys, nil
}

// b64 is base64url without padding (RFC 7515, section 2).
var b64 = base64.RawURLEncoding.Strict()

// key returns k as a jose.Key, and false when it is not a signing key of
// an allowed algorithm.
func (k jwk) key() (jose.Key, bool) {
	// A key for another use, or named for another algorithm, is skipped.
	alg := map[string]string{"OKP": jose.EdDSA, "RSA": jose.RS256, "EC": jose.ES256}[k.Kty]
	if alg == "" || k.Use != "" && k.Use != "sig" || k.Alg != "" && k.Alg != alg {
		return jose.Key{}, false
	}

	// Read the public key of its type.
	var pub any
	switch k.Kty {
	case "OKP":
		x, err := b64.DecodeString(k.X)
		if k.Crv != "Ed25519" || err != nil || len(x) != ed25519.PublicKeySize {
			return jose.Key{}, false
		}

		pub = ed25519.PublicKey(x)
	case "RSA":
		n, err1 := b64.DecodeString(k.N)
		e, err2 := b64.DecodeString(k.E)
		if errors.Join(err1, err2) != nil || len(e) == 0 || len(e) > 4 {
			return jose.Key{}, false
		}

		rk := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if rk.N.BitLen() < jose.MinRSABits {
			return jose.Key{}, false
		}

		pub = rk
	default:
		x, err1 := b64.DecodeString(k.X)
		y, err2 := b64.DecodeString(k.Y)
		if k.Crv != "P-256" || errors.Join(err1, err2) != nil || len(x) != 32 || len(y) != 32 {
			return jose.Key{}, false
		}

		ek, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), slices.Concat([]byte{4}, x, y))
		if err != nil {
			return jose.Key{}, false
		}

		pub = ek
	}

	return jose.Key{ID: k.Kid, Alg: alg, Public: pub}, true
}
