// Package oauth is OAuth 2.1 for Velocity apps, in three roles an app opens
// as it needs them:
//
//   - Resource guards routes with access tokens from an authorization
//     server. It is an auth driver: auth.Middleware puts the token's user
//     on the request and auth.Need checks its scopes. It serves the
//     protected resource metadata (RFC 9728) that tells a client where to
//     get a token.
//   - Issuer is the app's own authorization server: authorization code
//     with PKCE, refresh token rotation, client ID metadata documents and
//     pre-registered clients. The app keeps login and the consent page.
//   - Connector gets tokens from another app's authorization server for a
//     user of this app, keeps them encrypted, and refreshes them.
//
// Open reads the app's OAuth fields and opens each role whose settings are
// there: OAuthResourceURL turns on the Resource, OAuthIssuerURL the Issuer,
// OAuthConnectorRedirectURL the Connector.
package oauth

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"time"

	"go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/tablefile"
)

// Config is the settings of every role, which Open reads from the app's
// OAuth fields, such as OAuthResourceURL for ResourceURL. An app declares
// the fields of the roles it uses; the rest keep their defaults.
type Config struct {
	// ResourceURL is the canonical URL tokens must name as audience; it
	// turns the Resource on.
	ResourceURL string
	// ResourceIssuer is the one authorization server whose subjects are
	// this app's users.
	ResourceIssuer string
	// ResourceScopes are advertised in the metadata and the 401 challenge.
	ResourceScopes []string
	// ResourceName is the metadata's resource_name.
	ResourceName string
	// ResourceKeysTTL is how long fetched signing keys are kept.
	ResourceKeysTTL time.Duration

	// IssuerURL is the issuer identifier, endpoints under URL/oauth/; it
	// turns the Issuer on.
	IssuerURL string
	// IssuerKeys are Ed25519 seeds: the first signs, all verify, all are
	// in the JWKS.
	IssuerKeys []config.Secret
	// IssuerResources are the resource URLs a token may name (RFC 8707).
	IssuerResources []string
	// IssuerScopes are the scopes a client may ask for.
	IssuerScopes []string
	// IssuerAccessTTL is an access token's life.
	IssuerAccessTTL time.Duration
	// IssuerRefreshTTL is a refresh token's unused life; each use makes a
	// new one.
	IssuerRefreshTTL time.Duration
	// IssuerRefreshGrace is how long a replaced refresh token still
	// rotates once.
	IssuerRefreshGrace time.Duration
	// IssuerCodeTTL is an authorization code's life.
	IssuerCodeTTL time.Duration
	// IssuerConsentTTL is how long a consent page's form stays good.
	IssuerConsentTTL time.Duration
	// IssuerRegistration turns on RFC 7591 registration, deprecated by
	// MCP 2026-07-28.
	IssuerRegistration bool

	// ConnectorRedirectURL is the callback route, which calls Finish; it
	// turns the Connector on.
	ConnectorRedirectURL string
	// ConnectorMetadataURL is this app's client ID metadata document URL,
	// its client_id where the server supports it.
	ConnectorMetadataURL string
	// ConnectorName is the client_name.
	ConnectorName string
	// ConnectorRefresh is how long before expiry a token is refreshed.
	ConnectorRefresh time.Duration
	// ConnectorRegistration falls back to RFC 7591 at servers without
	// client ID metadata documents.
	ConnectorRegistration bool
}

// DefaultConfig returns keys kept 1h, 15m access tokens, 30-day refresh
// tokens with a 30s grace, 1m codes, 10m consent and refresh 1m early.
func DefaultConfig() Config {
	return Config{
		ResourceKeysTTL:    time.Hour,
		IssuerAccessTTL:    15 * time.Minute,
		IssuerRefreshTTL:   30 * 24 * time.Hour,
		IssuerRefreshGrace: 30 * time.Second,
		IssuerCodeTTL:      time.Minute,
		IssuerConsentTTL:   10 * time.Minute,
		ConnectorRefresh:   time.Minute,
	}
}

// Service holds the roles Open turned on; a role whose settings are absent
// is nil.
type Service struct {
	Resource  *Resource
	Issuer    *Issuer
	Connector *Connector
}

// Option changes how Open opens the roles.
type Option func(*options)

// options are what the Options set.
type options struct {
	// implies maps a scope to the scopes it holds too.
	implies map[string][]string
	// federated maps each issuer Federate added to its mapper.
	federated map[string]Mapper
	// pairs maps a resource to the issuer Pair gave it.
	pairs map[string]string
	// registered maps an issuer to the client Registered gave for it.
	registered map[string]registration
	// errs are the options that are wrong.
	errs []error
}

// registration is a client an issuer gave this app.
type registration struct {
	id     string
	secret config.Secret
}

// Open opens the roles the app's OAuth fields turn on. It fails when none
// is on, or on any setting of an on role that is wrong; it fetches nothing.
// Each role's tables are checked when the app serves, or at once when it
// does already. When the
// Issuer is on and ResourceIssuer is its URL, the Resource checks its
// tokens in process, with no fetch.
func Open(ctx context.Context, app *velocity.App, opts ...Option) (*Service, error) {
	// Read the settings from the app's OAuth fields.
	cfg := DefaultConfig()
	if err := appconfig.Read(app, "OAuth", &cfg); err != nil {
		return nil, err
	}

	// Collect the options.
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	// Check that some role is on.
	errs := slices.Clone(o.errs)
	if app == nil {
		errs = append(errs, errors.New("oauth: Open with a nil app"))
	}

	if cfg.ResourceURL == "" && cfg.IssuerURL == "" && cfg.ConnectorRedirectURL == "" {
		errs = append(errs, errors.New("oauth: no role is on: set OAUTH_RESOURCE_URL, OAUTH_ISSUER_URL or OAUTH_CONNECTOR_REDIRECT_URL"))
	}

	// Open the Issuer, then the Resource, which checks the Issuer's tokens
	// in process when ResourceIssuer is its URL.
	var svc Service
	if cfg.IssuerURL != "" {
		i, ierrs := newIssuer(app, cfg)
		svc.Issuer, errs = i, append(errs, ierrs...)
	}

	if cfg.ResourceURL != "" {
		r, rerrs := newResource(app, cfg, o, svc.Issuer)
		svc.Resource, errs = r, append(errs, rerrs...)
	}

	if cfg.ConnectorRedirectURL != "" {
		c, cerrs := newConnector(app, cfg, o)
		svc.Connector, errs = c, append(errs, cerrs...)
	}

	if err := errors.Join(errs...); err != nil {
		return nil, appconfig.Err(app, err)
	}

	// Check the tables of each role that is on when the server starts.
	if svc.Issuer != nil {
		errs = append(errs, tablefile.AtStart(ctx, app, func(ctx context.Context) error { return checkIssuer(ctx, app.DB) }))
	}

	if svc.Connector != nil {
		errs = append(errs, tablefile.AtStart(ctx, app, func(ctx context.Context) error { return checkConnector(ctx, app.DB) }))
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return &svc, nil
}

// Implies makes a token with a key scope hold its listed scopes too, such
// as apps:write holding apps:read.
func Implies(m map[string][]string) Option {
	m = maps.Clone(m)

	return func(o *options) {
		// Each key and each scope it holds is a scope token.
		for k, v := range m {
			if !scopeToken(k) || slices.ContainsFunc(v, func(s string) bool { return !scopeToken(s) }) {
				o.errs = append(o.errs, fmt.Errorf("oauth: Implies %q: each scope must be 1 to 128 visible ASCII characters other than \" and \\", k))
				return
			}
		}

		if o.implies == nil {
			o.implies = map[string][]string{}
		}

		for k, v := range m {
			o.implies[k] = append(o.implies[k], v...)
		}
	}
}

// Mapper turns a checked token from a federated issuer into this app's
// user ID; an error or "" refuses the token.
type Mapper func(ctx context.Context, a Access) (string, error)

// Federate makes the Resource take tokens from issuer too, with the user m
// returns for each; a subject from issuer is never a user ID by itself.
func Federate(issuer string, m Mapper) Option {
	return func(o *options) {
		// Refuse a bad issuer, a nil mapper and a second mapper.
		switch {
		case !issuerURL(issuer):
			o.errs = append(o.errs, fmt.Errorf("oauth: Federate issuer %q must be an https URL with no query or fragment", issuer))
			return
		case m == nil:
			o.errs = append(o.errs, fmt.Errorf("oauth: Federate issuer %q with a nil Mapper", issuer))
			return
		case o.federated[issuer] != nil:
			o.errs = append(o.errs, fmt.Errorf("oauth: Federate issuer %q twice", issuer))
			return
		}

		if o.federated == nil {
			o.federated = map[string]Mapper{}
		}

		o.federated[issuer] = m
	}
}

// Pair says resource takes tokens from issuer: Start goes there with no
// question to the user, and with the client Registered gave for issuer.
func Pair(resource, issuer string) Option {
	return func(o *options) {
		if o.pairs == nil {
			o.pairs = map[string]string{}
		}

		o.pairs[resource] = issuer
	}
}

// Registered uses the client ID and secret issuer gave this app, at that
// issuer only, and only for a resource Pair names with it. An empty secret
// is a public client.
func Registered(issuer, id string, secret config.Secret) Option {
	return func(o *options) {
		if o.registered == nil {
			o.registered = map[string]registration{}
		}

		o.registered[issuer] = registration{id: id, secret: secret}
	}
}

// Access is what a checked access token grants; Resource gives it as the
// request's auth.Detail.
type Access struct {
	// Issuer is the authorization server that issued the token.
	Issuer string
	// Subject is the user the token acts for, as the issuer names them.
	Subject string
	// ClientID is the client the user gave it to.
	ClientID string
	// Scopes are as granted, before any Implies.
	Scopes []string
	// Expires is when the token stops working.
	Expires time.Time
	// ID is the token's jti, or "".
	ID string
	// Grant is the grant the token came from, its sid claim; "" for a
	// token that names none.
	Grant string
}

// The errors of the shared code and the Connector.
var (
	// ErrNotHTTPS is a URL that must be https and is not.
	ErrNotHTTPS = errors.New("oauth: URL must be https")
	// ErrIssuer is metadata or a response whose issuer is not the one
	// expected.
	ErrIssuer = errors.New("oauth: issuer mismatch")
	// ErrNoPKCE is an authorization server that does not offer PKCE S256.
	ErrNoPKCE = errors.New("oauth: authorization server lacks PKCE S256")
	// ErrAudience is a token for another resource: a JWT whose aud does
	// not name it, or a Source bound to another URL. It is never sent.
	ErrAudience = errors.New("oauth: token audience is not the resource")
)

// The limits on settings.
const (
	// maxScopes is the most scopes a list holds.
	maxScopes = 32
	// maxScope is the longest scope, in bytes.
	maxScope = 128
)

// issuerURL reports whether s is an issuer identifier: an https URL with a
// host and no user, query or fragment (RFC 8414, section 2), written as
// url.URL writes it.
func issuerURL(s string) bool {
	u, err := url.Parse(s)

	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.String() == s
}

// isHTTPS reports whether s is an absolute https URL with a host.
func isHTTPS(s string) bool {
	u, err := url.Parse(s)

	return err == nil && u.Scheme == "https" && u.Host != ""
}

// validScopes reports whether scopes are at most maxScopes scope tokens,
// none twice.
func validScopes(scopes []string) bool {
	if len(scopes) > maxScopes {
		return false
	}

	seen := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		if !scopeToken(s) || seen[s] {
			return false
		}

		seen[s] = true
	}

	return true
}

// scopeToken reports whether s is 1 to maxScope bytes of %x21, %x23-5B and
// %x5D-7E (RFC 6749, section 3.3).
func scopeToken(s string) bool {
	if s == "" || len(s) > maxScope {
		return false
	}

	for _, c := range []byte(s) {
		if c < 0x21 || c > 0x7e || c == '"' || c == '\\' {
			return false
		}
	}

	return true
}

// bearerOnly is the one bearer method the Resource takes (RFC 6750,
// section 2.1).
var bearerOnly = []string{"header"}
