package cookie_test

import (
	"slices"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/session"
	_ "go.vel.build/velocity/session/cookie"
)

// TestDriver checks that importing the package registers the cookie driver
// and that session.New opens it, with nothing to close.
func TestDriver(t *testing.T) {
	if !slices.Contains(testkit.Imported("session"), "cookie") {
		t.Errorf("Drivers = %q, want cookie in it", testkit.Imported("session"))
	}

	keys, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	if err != nil {
		t.Fatal(err)
	}

	cfg := session.DefaultConfig()
	cfg.Driver = "cookie"
	m, err := session.New(cfg, keys)
	if err != nil {
		t.Fatal(err)
	}

	if err := m.Close(); err != nil {
		t.Errorf("Close = %v; want nil", err)
	}
}
