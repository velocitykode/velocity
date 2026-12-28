package oauth

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
)

// Source gives the access token for each call to one resource.
type Source interface {
	// Resource returns the canonical URL its tokens are for (RFC 8707).
	Resource() string
	// Token returns a token valid for at least ConnectorRefresh,
	// refreshing first when needed: once per key across this process, and
	// under a lease across processes. It returns *ConsentNeeded when there
	// is no connection or the refresh token is refused.
	Token(ctx context.Context) (config.Secret, error)
	// Refused takes a 401 or 403 the resource answered a call made with
	// token. nil means a retry may pass (401 invalid_token: the token is
	// dropped and the next Token refreshes). A 403 insufficient_scope, or
	// a second 401, returns *ConsentNeeded.
	Refused(ctx context.Context, token config.Secret, resp *http.Response) error
}

// Static returns a Source of one fixed token for resource, such as an API
// key; its Refused always returns *ConsentNeeded.
//
// A resource that is not a canonical https URL gives a Source whose Token
// fails: Static has no error of its own.
func Static(resource string, token config.Secret) Source {
	return staticSource{resource: resource, token: token}
}

// staticSource is the Source Static returns.
type staticSource struct {
	resource string
	token    config.Secret
}

// Resource returns the resource.
func (s staticSource) Resource() string { return s.resource }

// Token returns the token, for a canonical resource only.
func (s staticSource) Token(context.Context) (config.Secret, error) {
	if _, ok := canonicalURL(s.resource); !ok {
		return config.Secret{}, errSourceResource
	}

	return s.token, nil
}

// Refused returns *ConsentNeeded: a fixed token cannot be renewed. The
// challenge's scopes are the server's text: only valid, distinct scope
// tokens are kept, at most maxScopes.
func (s staticSource) Refused(_ context.Context, _ config.Secret, resp *http.Response) error {
	ch, _ := ReadChallenge(s.resource, resp)
	ch.Scopes = union(nil, ch.Scopes)

	return &ConsentNeeded{Resource: s.resource, Scopes: ch.Scopes, Challenge: ch}
}

// ConsentNeeded is the error of a Source whose owner must connect again, in
// a browser, with Scopes: the old scopes and the challenge's, unioned.
type ConsentNeeded struct {
	Owner, Resource string
	Scopes          []string
	Challenge       Challenge
}

// Error names the resource.
func (e *ConsentNeeded) Error() string {
	return "oauth: consent needed to call " + e.Resource
}

// union returns the valid scopes of a, then of b, each once, at most
// maxScopes: a server names them, and they ride in cookies and rows.
func union(a, b []string) []string {
	out := validOnly(slices.Concat(a, b))

	return out[:min(len(out), maxScopes)]
}

// validOnly returns the scope tokens of scopes, each once, in order; any
// other is dropped.
func validOnly(scopes []string) []string {
	var out []string
	for _, v := range scopes {
		if scopeToken(v) && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}

	return out
}

// errSourceResource is a Source or Static for a resource that is not a
// canonical https URL; its Token returns it.
var errSourceResource = errors.New("oauth: a token source needs a canonical https resource URL")

// errNoService is a Service for a resource no Pair names, or whose issuer
// no Registered client is for.
var errNoService = errors.New("oauth: Service needs a Pair for the resource and a Registered client at its issuer")

// userSource is the Source of one owner's connection to one resource.
type userSource struct {
	c               *Connector
	owner, resource string
	// mu guards refusals, the 401s invalid_token Refused has taken for the
	// token Token gave last, last.
	mu       sync.Mutex
	refusals int
	last     config.Secret
}

// Resource returns the resource.
func (s *userSource) Resource() string { return s.resource }

// Token returns the access token, refreshed first when it ends within
// ConnectorRefresh: once per connection in this process, under a lease
// across processes.
func (s *userSource) Token(ctx context.Context) (config.Secret, error) {
	// A canonical resource only.
	c := s.c
	if _, ok := canonicalURL(s.resource); !ok {
		return config.Secret{}, errSourceResource
	}

	// The kept token, while it has long enough; else refresh it, once
	// across the callers here.
	t, found, err := c.row(ctx, s.owner, s.resource)
	var v string
	switch {
	case err != nil:
		return config.Secret{}, err
	case !found:
		return config.Secret{}, &ConsentNeeded{Owner: s.owner, Resource: s.resource}
	case !c.due(t.ExpiresAt, t.UpdatedAt):
		v = c.opened(t).Access
	default:
		if v, err = c.refreshes.do(ctx, flightKey{kind: "refresh", owner: s.owner, resource: s.resource}, func(ctx context.Context) (string, error) { return c.leased(ctx, s.owner, s.resource) }); err != nil {
			return config.Secret{}, err
		}
	}

	// A new token starts its 401s afresh.
	token := config.NewSecret(v)
	s.mu.Lock()
	if token != s.last {
		s.last, s.refusals = token, 0
	}
	s.mu.Unlock()

	return token, nil
}

// Refused takes the resource's 401 or 403. A refusal of a token Token no
// longer gives is ignored. The first 401 invalid_token marks the token
// ended, so the next Token refreshes; a second for the same token, any
// other 401, or a 403 insufficient_scope, is *ConsentNeeded with the
// scopes the challenge adds.
func (s *userSource) Refused(ctx context.Context, token config.Secret, resp *http.Response) error {
	// A token that is no longer the current one: nothing to mark.
	ch, _ := ReadChallenge(s.resource, resp)
	s.mu.Lock()
	stale := token != s.last
	s.mu.Unlock()
	if stale && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		return nil
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized && ch.Error == "invalid_token":
		s.mu.Lock()
		s.refusals++
		first := s.refusals == 1
		s.mu.Unlock()
		if first {
			if _, err := db.Exec(ctx, s.c.d, `UPDATE oauth_tokens SET expires_at = $3 WHERE owner = $1 AND resource = $2`, s.owner, s.resource, now()); err != nil {
				return fmt.Errorf("oauth: drop token: %w", err)
			}

			return nil
		}
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden && ch.Error == "insufficient_scope":
	default:
		return fmt.Errorf("oauth: Refused takes a 401 or a 403 insufficient_scope, not %d", resp.StatusCode)
	}

	// The owner must connect again, with the old scopes and the new.
	t, _, _ := s.c.row(ctx, s.owner, s.resource)

	return &ConsentNeeded{Owner: s.owner, Resource: s.resource, Scopes: union(t.scopes(), ch.Scopes), Challenge: ch}
}

// leased refreshes owner's token for resource under the row's lease: the
// process that takes it refreshes; any other reads the row again each
// leasePoll until the token is renewed or the lease ends.
func (c *Connector) leased(ctx context.Context, owner, resource string) (string, error) {
	for {
		// Take the lease, or see who holds it.
		at := now()
		lease := at.Add(leaseFor)
		n, err := db.Exec(ctx, c.d, `UPDATE oauth_tokens SET lease_until = $3 WHERE owner = $1 AND resource = $2 AND (lease_until IS NULL OR lease_until < $4)`, owner, resource, lease, at)
		if err != nil {
			return "", fmt.Errorf("oauth: lease token: %w", err)
		}

		if n == 1 {
			return c.renew(ctx, owner, resource, lease)
		}

		// Another process holds it: wait, then read the row again.
		<-time.After(leasePoll)
		t, found, err := c.row(ctx, owner, resource)
		switch {
		case err != nil:
			return "", err
		case !found:
			return "", &ConsentNeeded{Owner: owner, Resource: resource}
		case !c.due(t.ExpiresAt, t.UpdatedAt):
			return c.opened(t).Access, nil
		}
	}
}

// renew refreshes owner's token for resource at the issuer on its row,
// holding the lease, and releases it when done. The lease's end, the
// lease_until value written when it was taken, names its holder: no other
// process writes the same one while this lease runs. A refused refresh token
// drops the connection: the owner must connect again. Every write after
// the refresh matches the row by its lease, so a connection deleted
// meanwhile, by Disconnect, stays deleted.
func (c *Connector) renew(ctx context.Context, owner, resource string, lease time.Time) (string, error) {
	// Release the lease however this ends; the write clears it too.
	defer db.Exec(context.WithoutCancel(ctx), c.d, `UPDATE oauth_tokens SET lease_until = NULL WHERE owner = $1 AND resource = $2 AND lease_until = $3`, owner, resource, lease)

	// Read the row under the lease: another process may have just renewed
	// it, and a row with no refresh token keeps its token to its end.
	t, found, err := c.row(ctx, owner, resource)
	switch {
	case err != nil:
		return "", err
	case !found:
		return "", &ConsentNeeded{Owner: owner, Resource: resource}
	case !c.due(t.ExpiresAt, t.UpdatedAt), t.Refresh == nil && time.Now().Before(t.ExpiresAt):
		return c.opened(t).Access, nil
	case t.Refresh == nil:
		return "", &ConsentNeeded{Owner: owner, Resource: resource, Scopes: t.scopes()}
	}

	// Refresh at the issuer on the row.
	md, err := c.server(ctx, t.Issuer)
	if err != nil {
		return "", err
	}

	secret, err := c.secretFor(ctx, t.Issuer, t.ClientID)
	if err != nil {
		return "", err
	}

	old := c.opened(t)
	tr, err := c.tokenCall(ctx, md.TokenEndpoint, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {old.Refresh}, "resource": {resource}}, t.ClientID, secret)
	tre, refused := errors.AsType[*tokenRefused](err)
	switch {
	case refused && tre.code == "invalid_grant":
		return "", c.drop(ctx, t, lease, &ConsentNeeded{Owner: owner, Resource: resource, Scopes: t.scopes()})
	case err != nil:
		c.log.Warn(ctx, "oauth: refresh failed; the connection is kept", "issuer", t.Issuer, "error", errorKind(err))
		return "", err
	case !audienceOK(tr.Access, resource):
		c.revokeAt(ctx, md.RevocationEndpoint, tr, t.ClientID, secret)
		return "", c.drop(ctx, t, lease, ErrAudience)
	}

	// Keep the new tokens, and the old refresh token when none came, only
	// on the row still under this lease; a row gone meanwhile was
	// disconnected: revoke what came, and the owner must connect again.
	scopes := strings.Fields(tr.Scope)
	if len(scopes) == 0 {
		scopes = t.scopes()
	}

	refresh := t.Refresh
	if tr.Refresh != "" {
		s := sealJSON(c.sealer, purposeToken, tr.Refresh)
		refresh = &s
	}

	granted, _ := json.Marshal(scopes)
	at := now()
	n, err := db.Exec(ctx, c.d, `UPDATE oauth_tokens SET scopes = $4, access = $5, refresh = $6, expires_at = $7, lease_until = NULL, updated_at = $8 WHERE owner = $1 AND resource = $2 AND lease_until = $3`,
		owner, resource, lease, string(granted), sealJSON(c.sealer, purposeToken, tr.Access), refresh, expiry(at, tr), at)
	switch {
	case err != nil:
		return "", fmt.Errorf("oauth: keep tokens: %w", err)
	case n == 0:
		// Not under this lease any more: revoke what came. A row still
		// there was leased by another after this lease ran out.
		c.revokeAt(ctx, md.RevocationEndpoint, tr, t.ClientID, secret)
		if _, found, _ := c.row(ctx, owner, resource); found {
			return "", errLeaseLost
		}

		return "", &ConsentNeeded{Owner: owner, Resource: resource, Scopes: t.scopes()}
	}

	return tr.Access, nil
}

// errLeaseLost is a refresh that outlived its lease: another process
// refreshes the token, and this one's tokens are revoked.
var errLeaseLost = errors.New("oauth: the refresh outlived its lease; try again")

// errorKind names how err failed, never its text: the token endpoint's
// error code, or error.
func errorKind(err error) string {
	if tre, ok := errors.AsType[*tokenRefused](err); ok {
		return cmpStr(tre.code, "refused")
	}

	return "error"
}

// cmpStr returns a, or b when a is "".
func cmpStr(a, b string) string {
	if a == "" {
		return b
	}

	return a
}

// drop deletes t's connection, while it is under lease, and returns why,
// or the delete's error.
func (c *Connector) drop(ctx context.Context, t tokenRow, lease time.Time, why error) error {
	if _, err := db.Exec(ctx, c.d, `DELETE FROM oauth_tokens WHERE owner = $1 AND resource = $2 AND lease_until = $3`, t.Owner, t.Resource, lease); err != nil {
		return fmt.Errorf("oauth: drop connection: %w", err)
	}

	return why
}

// serviceSource is the Source of Service: this app's own token from the
// client credentials grant, kept in memory.
type serviceSource struct {
	c        *Connector
	resource string
	scopes   []string
	// mu guards token, kept, expires and refusals.
	mu            sync.Mutex
	token         config.Secret
	kept, expires time.Time
	refusals      int
}

// Resource returns the resource.
func (s *serviceSource) Resource() string { return s.resource }

// Token returns the app's token, fetched again when it ends within
// ConnectorRefresh, once across the callers here.
func (s *serviceSource) Token(ctx context.Context) (config.Secret, error) {
	// The kept token, while it has long enough.
	if _, ok := canonicalURL(s.resource); !ok {
		return config.Secret{}, errSourceResource
	}

	s.mu.Lock()
	tok, kept, exp := s.token, s.kept, s.expires
	s.mu.Unlock()
	if tok != (config.Secret{}) && !s.c.due(exp, kept) {
		return tok, nil
	}

	// Else fetch one.
	v, err := s.c.refreshes.do(ctx, flightKey{kind: "service", resource: s.resource, scopes: strings.Join(s.scopes, " ")}, s.fetch)

	return config.NewSecret(v), err
}

// fetch gets a token with the client credentials grant (RFC 6749, section
// 4.4) from the issuer Pair names for the resource, as the client
// Registered gave there.
func (s *serviceSource) fetch(ctx context.Context) (string, error) {
	// The issuer and the client.
	c := s.c
	issuer, paired := c.pairs[s.resource]
	reg, ok := c.registered[issuer]
	if !paired || !ok {
		return "", errNoService
	}

	md, err := c.server(ctx, issuer)
	if err != nil {
		return "", err
	}

	// Ask, and check the audience.
	form := url.Values{"grant_type": {"client_credentials"}, "resource": {s.resource}}
	if len(s.scopes) > 0 {
		form.Set("scope", strings.Join(s.scopes, " "))
	}

	tr, err := c.tokenCall(ctx, md.TokenEndpoint, form, reg.id, reg.secret)
	if err != nil {
		return "", err
	}

	if !audienceOK(tr.Access, s.resource) {
		c.revokeAt(ctx, md.RevocationEndpoint, tr, reg.id, reg.secret)
		return "", ErrAudience
	}

	// Keep it; a new token starts its 401s afresh.
	at := time.Now()
	s.mu.Lock()
	s.token, s.kept, s.expires, s.refusals = config.NewSecret(tr.Access), at, expiry(at, tr), 0
	s.mu.Unlock()

	return tr.Access, nil
}

// Refused takes the resource's 401 or 403. A refusal of a token no
// longer kept is ignored. The first 401 invalid_token ends the kept token,
// so the next Token fetches; a second, any other 401, or a 403, is
// *ConsentNeeded.
func (s *serviceSource) Refused(_ context.Context, token config.Secret, resp *http.Response) error {
	ch, _ := ReadChallenge(s.resource, resp)
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case token != s.token:
		return nil
	case resp.StatusCode == http.StatusUnauthorized && ch.Error == "invalid_token":
		s.refusals++
		if s.refusals == 1 {
			s.expires = time.Now()
			return nil
		}
	}

	return &ConsentNeeded{Resource: s.resource, Scopes: union(s.scopes, ch.Scopes), Challenge: ch}
}
