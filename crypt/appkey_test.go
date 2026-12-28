package crypt_test

import (
	"os"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
)

// TestLoadMadeKey checks that crypt takes the app key config.Load writes in
// a source checkout, so the two keep one form.
func TestLoadMadeKey(t *testing.T) {
	// Work in a checkout whose .env lacks the key.
	t.Chdir(t.TempDir())
	for name, text := range map[string]string{"go.mod": "module shop\n", ".env": "\n"} {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("CRYPT_TEST_APP_KEY", "")
	if err := os.Unsetenv("CRYPT_TEST_APP_KEY"); err != nil {
		t.Fatal(err)
	}

	// Load writes it, and says so on stderr.
	cfg, err := config.Load[struct {
		AppKey config.Secret `env:"CRYPT_TEST_APP_KEY"`
	}]()
	if err != nil {
		t.Fatal(err)
	}

	// crypt opens a keyring on it.
	if _, err := crypt.New(crypt.Config{Key: cfg.AppKey}); err != nil {
		t.Errorf("crypt.New(made key) = %v", err)
	}
}
