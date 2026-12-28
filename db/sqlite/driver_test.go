package sqlite

import (
	"context"
	"errors"
	"slices"
	"testing"

	"go.vel.build/velocity/internal/testkit"
)

// TestRegistered checks that importing the package registers its schemes.
func TestRegistered(t *testing.T) {
	// The suite's fault driver in faults_test.go registers too; leave it out.
	got := slices.DeleteFunc(testkit.Imported("db"), func(n string) bool { return n == "faulty" })
	if !slices.Equal(got, []string{"sqlite"}) {
		t.Errorf("Drivers = %q", got)
	}
}

// TestKindPlain checks that Kind maps no error but SQLite's own.
func TestKindPlain(t *testing.T) {
	if (driver{}).Kind(errors.New("x")) != nil {
		t.Error("a plain error mapped")
	}
}

// TestOpenMemoryCanceled checks that a memory database whose pin cannot be
// taken, as with an ended context, fails Open. The pool opens on its own
// context now, so only a direct call reaches this.
func TestOpenMemoryCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := (driver{}).Open(ctx, "sqlite://:memory:"); !errors.Is(err, context.Canceled) {
		t.Errorf("Open = %v, want the context's error", err)
	}
}
