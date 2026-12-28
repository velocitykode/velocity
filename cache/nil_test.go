package cache

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// TestNil checks every exported method of a nil Cache and of its Space, the
// cache of an app without a CacheDriver: none panics, Close does nothing,
// and each call on the space fails with an ErrNoDriver that says what to add.
func TestNil(t *testing.T) {
	const want = "cache: no driver: add CacheDriver to the config, set CACHE_DRIVER and import the driver's package"

	var c *Cache
	ctx, s := t.Context(), c.Space("reports")
	calls := map[string]func() error{
		"Get": func() error {
			v, ok, err := s.Get(ctx, "k")
			if v != nil || ok {
				t.Errorf("Get = %v, %v, want nothing", v, ok)
			}

			return err
		},
		"Set":    func() error { return s.Set(ctx, "k", []byte("v"), 0) },
		"Delete": func() error { return s.Delete(ctx, "k") },
		"Count": func() error {
			n, err := s.Count(ctx, "k", time.Minute)
			if n != refused {
				t.Errorf("Count = %d, want %d, above any limit", n, refused)
			}

			return err
		},
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrNoDriver) || err.Error() != want {
			t.Errorf("%s = %v, want %s", name, err, want)
		}
	}

	// Remember does not run fn: its result could not be kept.
	_, err := Remember(ctx, s, "k", 0, String, func(context.Context) (string, error) {
		t.Error("Remember ran fn")

		return "", nil
	})
	if !errors.Is(err, ErrNoDriver) {
		t.Errorf("Remember = %v, want ErrNoDriver", err)
	}

	// A bad space name does not hide that there is no driver.
	if err := c.Space("").Delete(ctx, "k"); !errors.Is(err, ErrNoDriver) {
		t.Errorf("Delete in a space without a name = %v, want ErrNoDriver", err)
	}

	if err := c.Close(); err != nil {
		t.Errorf("Close = %v, want nil", err)
	}

	// A method added later must join this test.
	for m := range reflect.TypeFor[*Space]().Methods() {
		if calls[m.Name] == nil {
			t.Errorf("Space.%s is not tested on a nil Cache", m.Name)
		}
	}

	for m := range reflect.TypeFor[*Cache]().Methods() {
		if m.Name != "Space" && m.Name != "Close" {
			t.Errorf("Cache.%s is not tested on a nil Cache", m.Name)
		}
	}
}
