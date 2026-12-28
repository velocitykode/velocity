package token

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/config"
)

// TestAuthenticate checks the headers the driver lets in and refuses, each
// refusal wrapping auth.ErrNoUser.
func TestAuthenticate(t *testing.T) {
	d := New(config.NewSecret("s3cret-0123456789abcdef0123456789abcdef"), "api")
	for _, c := range []struct {
		header string
		user   string
	}{
		{"Bearer s3cret-0123456789abcdef0123456789abcdef", "api"},
		{"bearer s3cret-0123456789abcdef0123456789abcdef", "api"},
		{"BEARER s3cret-0123456789abcdef0123456789abcdef", "api"},
		{"Bearer   s3cret-0123456789abcdef0123456789abcdef", "api"},
		{"", ""},
		{"Bearer", ""},
		{"Bearer ", ""},
		{"Bearer s3cre", ""},
		{"Bearer s3cret-0123456789abcdef0123456789abcdef ", ""},
		{"Bearer s3cretx", ""},
		{"Basic s3cret-0123456789abcdef0123456789abcdef", ""},
		{"s3cret-0123456789abcdef0123456789abcdef", ""},
	} {
		r := httptest.NewRequest("GET", "/api", nil)
		if c.header != "" {
			r.Header.Set("Authorization", c.header)
		}

		user, err := d.Authenticate(r)
		if user != c.user || (c.user == "") != errors.Is(err, auth.ErrNoUser) {
			t.Errorf("%q = %q, %v; want %q", c.header, user, err, c.user)
		}
	}
}

// TestTwoHeaders checks that two Authorization headers let no request in,
// even when both send the secret.
func TestTwoHeaders(t *testing.T) {
	r := httptest.NewRequest("GET", "/api", nil)
	r.Header.Add("Authorization", "Bearer s3cret-0123456789abcdef0123456789abcdef")
	r.Header.Add("Authorization", "Bearer s3cret-0123456789abcdef0123456789abcdef")
	if user, err := New(config.NewSecret("s3cret-0123456789abcdef0123456789abcdef"), "api").Authenticate(r); user != "" || !errors.Is(err, auth.ErrNoUser) {
		t.Errorf("two headers = %q, %v; want no user", user, err)
	}
}

// TestEmptySecret checks that a driver without a secret lets no request in,
// not even one that sends an empty token.
func TestEmptySecret(t *testing.T) {
	d := New(config.Secret{}, "api")
	for _, header := range []string{"Bearer ", "Bearer x"} {
		r := httptest.NewRequest("GET", "/api", nil)
		r.Header.Set("Authorization", header)
		if user, err := d.Authenticate(r); user != "" || !errors.Is(err, auth.ErrNoUser) {
			t.Errorf("%q = %q, %v; want no user", header, user, err)
		}
	}
}

// TestChallenge checks the scheme Required names.
func TestChallenge(t *testing.T) {
	if got := New(config.NewSecret("s3cret-0123456789abcdef0123456789abcdef"), "api").Challenge(); got != "Bearer" {
		t.Errorf("Challenge = %q, want Bearer", got)
	}
}

// TestNewEmptyUser checks that New panics without a user.
func TestNewEmptyUser(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("New with an empty user did not panic")
		}
	}()

	New(config.NewSecret("s3cret-0123456789abcdef0123456789abcdef"), "")
}

// TestNewShortSecret checks that New panics on a secret under 32 bytes, and
// takes one of 32 bytes or none.
func TestNewShortSecret(t *testing.T) {
	func() {
		defer func() {
			if p := recover(); p != "token: secret must be at least 32 bytes" {
				t.Errorf("panic = %v", p)
			}
		}()

		New(config.NewSecret(strings.Repeat("s", 31)), "api")
	}()

	New(config.NewSecret(strings.Repeat("s", 32)), "api")
	New(config.Secret{}, "api")
}
