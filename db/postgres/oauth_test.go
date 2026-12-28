package postgres_test

import (
	"testing"

	"go.vel.build/velocity/internal/oauthtest"
)

// TestOAuthIssuer runs the oauth Issuer suite on new schemas of the test
// server.
func TestOAuthIssuer(t *testing.T) {
	url := serverURL(t)
	oauthtest.Run(t, func(t testing.TB) string { return schema(t, url) })
}
