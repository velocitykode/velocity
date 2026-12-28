package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"go.vel.build/velocity/config"
)

// TestCheckout checks that a go.mod in the working folder or a parent marks
// a source checkout, and that a folder without one is not.
func TestCheckout(t *testing.T) {
	// A folder with no go.mod above it, as on a server.
	root := t.TempDir()
	t.Chdir(root)
	if config.Checkout() {
		t.Fatal("no go.mod: Checkout = true")
	}

	// A go.mod in the folder, then in a parent.
	if err := os.WriteFile("go.mod", []byte("module shop\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if !config.Checkout() {
		t.Error("go.mod here: Checkout = false")
	}

	if err := os.MkdirAll("cmd/api", 0o755); err != nil {
		t.Fatal(err)
	}

	t.Chdir(filepath.Join(root, "cmd/api"))
	if !config.Checkout() {
		t.Error("go.mod above: Checkout = false")
	}
}
