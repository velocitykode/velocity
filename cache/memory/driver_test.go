package memory

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"go.vel.build/velocity/cache"
	"go.vel.build/velocity/config"
)

// newCache returns a cache over a new store bounded by max, and the store.
func newCache(t testing.TB, max int64) (*cache.Cache, *store) {
	t.Helper()
	m := newStore(max)
	c, err := cache.NewStore(cache.DefaultConfig(), m)
	if err != nil {
		t.Fatal(err)
	}

	return c, m
}

// TestDriver checks that cache.New opens a store through the driver, split by
// MaxBytes, and that Open refuses a MaxBytes too small for one entry and one
// count.
func TestDriver(t *testing.T) {
	if (driver{}).Name() != "memory" {
		t.Errorf("Name = %q, want memory", (driver{}).Name())
	}

	// An eighth of MaxBytes goes to counts, the rest to values.
	cfg := cache.DefaultConfig()
	cfg.MaxBytes = 8000
	s, err := (driver{}).Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	if m := s.(*store); m.max != 7000 || m.countMax != 1000 {
		t.Errorf("max = %d, countMax = %d, want 7000, 1000", m.max, m.countMax)
	}

	// cache.New opens it, and Close leaves it alone.
	cfg = cache.DefaultConfig()
	cfg.Driver = "memory"
	c, err := cache.New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}

	// MaxBytes must hold one entry and one count.
	for _, max := range []int64{-1, 0, 100, minBytes - 1} {
		cfg.MaxBytes = max
		_, err := cache.New(t.Context(), cfg)
		want := fmt.Sprintf("cache: MaxBytes=%d must be at least 4256, room for one entry and one count", max)
		if _, ok := errors.AsType[*config.SettingError](err); !ok || err.Error() != want {
			t.Errorf("New with MaxBytes %d = %v, want the SettingError %s", max, err, want)
		}
	}

	// At the least, a value with the shortest key and a count both fit.
	cfg.MaxBytes = minBytes
	cfg.Prefix = "p"
	c, err = cache.New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	sp := c.Space("s")
	if err := sp.Set(t.Context(), "k", []byte("v"), time.Minute); err != nil {
		t.Errorf("Set at the least MaxBytes = %v", err)
	}

	if _, err := sp.Count(t.Context(), "n", time.Minute); err != nil {
		t.Errorf("Count at the least MaxBytes = %v", err)
	}
}
