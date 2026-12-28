package postgres

import (
	"errors"
	"slices"
	"testing"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/testkit"
)

// TestRegistered checks that importing the package registers its schemes.
func TestRegistered(t *testing.T) {
	if got := testkit.Imported("db"); !slices.Equal(got, []string{"postgres", "postgresql"}) {
		t.Errorf("Drivers = %q", got)
	}
}

// TestKindPlain checks that Kind maps no error but a Postgres one.
func TestKindPlain(t *testing.T) {
	if (driver{}).Kind(errors.New("x")) != nil {
		t.Error("a plain error mapped")
	}
}

// TestDSN checks that dsn adds timezone=UTC and a 10s connect_timeout
// unless the URL sets its own, and refuses a #.
func TestDSN(t *testing.T) {
	for url, want := range map[string]string{
		"postgres://h/d":                     "postgres://h/d?timezone=UTC&connect_timeout=10",
		"postgres://h/d?sslmode=disable":     "postgres://h/d?sslmode=disable&timezone=UTC&connect_timeout=10",
		"postgres://h/d?connect_timeout=3":   "postgres://h/d?connect_timeout=3&timezone=UTC",
		"postgres://h/d?TimeZone=Asia/Tokyo": "postgres://h/d?TimeZone=Asia/Tokyo&connect_timeout=10",
	} {
		if got, err := dsn(url); err != nil || got != want {
			t.Errorf("dsn(%q) = %q, %v; want %q", url, got, err, want)
		}
	}

	if _, err := dsn("postgres://h/d#x"); !errors.Is(err, db.ErrURL) {
		t.Errorf("dsn with # = %v, want ErrURL", err)
	}
}
