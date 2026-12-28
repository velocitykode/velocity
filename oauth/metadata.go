package oauth

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.vel.build/velocity/httpclient"
)

// ResourceMetadata is the protected resource metadata (RFC 9728, section 2).
type ResourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported,omitzero"`
	BearerMethods        []string `json:"bearer_methods_supported,omitzero"`
	ResourceName         string   `json:"resource_name,omitzero"`
}

// ServerMetadata is the authorization server metadata (RFC 8414, section
// 2; RFC 9207, section 3; the client ID metadata document draft).
type ServerMetadata struct {
	Issuer                   string   `json:"issuer"`
	AuthorizationEndpoint    string   `json:"authorization_endpoint"`
	TokenEndpoint            string   `json:"token_endpoint"`
	JWKSURI                  string   `json:"jwks_uri,omitzero"`
	RevocationEndpoint       string   `json:"revocation_endpoint,omitzero"`
	RegistrationEndpoint     string   `json:"registration_endpoint,omitzero"`
	ScopesSupported          []string `json:"scopes_supported,omitzero"`
	ResponseTypes            []string `json:"response_types_supported"`
	GrantTypes               []string `json:"grant_types_supported,omitzero"`
	TokenAuthMethods         []string `json:"token_endpoint_auth_methods_supported,omitzero"`
	CodeChallengeMethods     []string `json:"code_challenge_methods_supported,omitzero"`
	IssResponseParameter     bool     `json:"authorization_response_iss_parameter_supported,omitzero"`
	ClientIDMetadataDocument bool     `json:"client_id_metadata_document_supported,omitzero"`
}

// The limits on what the package fetches.
const (
	// fetchTimeout bounds one key or metadata fetch.
	fetchTimeout = 5 * time.Second
	// maxFetch is the largest key set or metadata a fetch reads, in bytes.
	maxFetch = 64 << 10
)

// The well-known names metadata lives under.
const (
	// resourceWellKnown is the protected resource metadata (RFC 9728,
	// section 3).
	resourceWellKnown = "oauth-protected-resource"
	// serverWellKnown is the authorization server metadata (RFC 8414,
	// section 3).
	serverWellKnown = "oauth-authorization-server"
	// openIDWellKnown is OpenID Connect Discovery 1.0, section 4.
	openIDWellKnown = "openid-configuration"
)

// wellKnown returns the URL of the well-known name for u: the name goes
// between the host and the path, the path's last slash dropped (RFC 8414,
// section 3.1; RFC 9728, section 3.1).
func wellKnown(u *url.URL, name string) string {
	return u.Scheme + "://" + u.Host + "/.well-known/" + name + strings.TrimSuffix(u.EscapedPath(), "/")
}

// serverURLs returns the metadata URLs of issuer in the order a client
// tries them: RFC 8414, then OpenID Connect with the name inserted, then,
// for an issuer with a path, OpenID Connect with the name appended. issuer
// was checked by issuerURL.
func serverURLs(issuer string) []string {
	u, _ := url.Parse(issuer)
	urls := []string{wellKnown(u, serverWellKnown), wellKnown(u, openIDWellKnown)}
	if path := strings.TrimSuffix(u.EscapedPath(), "/"); path != "" {
		urls = append(urls, u.Scheme+"://"+u.Host+path+"/.well-known/"+openIDWellKnown)
	}

	return urls
}

// statusError is a fetch answered with a status other than 200.
type statusError struct{ status int }

// Error names the status.
func (e *statusError) Error() string { return fmt.Sprintf("oauth: fetch answered status %d", e.status) }

// discover fetches issuer's metadata from the first URL of serverURLs that
// answers with other than a 4xx, and checks it names issuer.
func discover(ctx context.Context, c *httpclient.Client, issuer string) (ServerMetadata, error) {
	var err error
	for _, u := range serverURLs(issuer) {
		// Take the first answer; a 4xx moves to the next URL.
		var b []byte
		b, err = fetch(ctx, c, u)
		if se, ok := errors.AsType[*statusError](err); ok && se.status < 500 {
			continue
		}

		if err != nil {
			return ServerMetadata{}, err
		}

		// Read it and check its issuer (RFC 8414, section 3.3).
		var md ServerMetadata
		if err := json.Unmarshal(b, &md); err != nil {
			return ServerMetadata{}, fmt.Errorf("oauth: metadata of %s does not decode", issuer)
		}

		if md.Issuer != issuer {
			return ServerMetadata{}, fmt.Errorf("%w: metadata of %s", ErrIssuer, issuer)
		}

		return md, nil
	}

	return ServerMetadata{}, err
}

// fetch returns the body of a GET of u through c, in fetchTimeout and at
// most maxFetch bytes. A status other than 200 is a *statusError.
func fetch(ctx context.Context, c *httpclient.Client, u string) ([]byte, error) {
	b, _, _, err := fetchMax(ctx, c, u, maxFetch)

	return b, err
}

// fetchMax returns the body and header of a GET of u through c, and the
// URL that answered after any redirects, in fetchTimeout and at most limit
// bytes. A status other than 200 is a *statusError.
func fetchMax(ctx context.Context, c *httpclient.Client, u string, limit int64) ([]byte, http.Header, string, error) {
	// Send the GET within its time.
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	resp, err := c.Get(ctx, u, httpclient.MaxBody(limit))
	if err != nil {
		return nil, nil, "", err
	}
	defer resp.Body.Close()

	// Refuse any status but 200, then read the body.
	if resp.StatusCode != http.StatusOK {
		return nil, nil, "", &statusError{resp.StatusCode}
	}

	b, err := io.ReadAll(resp.Body)

	return b, resp.Header, resp.Request.URL.String(), err
}
