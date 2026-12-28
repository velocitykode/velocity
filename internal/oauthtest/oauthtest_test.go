package oauthtest

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.vel.build/velocity/auth"
)

// TestRun runs the suite on the fake database.
func TestRun(t *testing.T) {
	Run(t, openFake)
}

// TestKeyUser checks the API key driver of the Delegated test names u1 for
// its key only.
func TestKeyUser(t *testing.T) {
	// The key names u1.
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer shop_k_KEY")
	if user, err := (keyUser{}).Authenticate(r); user != "u1" || err != nil {
		t.Errorf("Authenticate = %q, %v", user, err)
	}

	// Any other names no one.
	r.Header.Set("Authorization", "Bearer other")
	if _, err := (keyUser{}).Authenticate(r); !errors.Is(err, auth.ErrNoUser) {
		t.Errorf("Authenticate of another key = %v", err)
	}

	if c := (keyUser{}).Challenge(); c != "Bearer" {
		t.Errorf("Challenge = %q", c)
	}
}
