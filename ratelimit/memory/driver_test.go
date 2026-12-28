package memory

import (
	"testing"

	"go.vel.build/velocity/ratelimit"
)

// TestDriver checks that ratelimit.OpenStore opens a store of Size keys
// through the driver, and refuses a Size below 1.
func TestDriver(t *testing.T) {
	if (driver{}).Name() != "memory" {
		t.Errorf("Name = %q, want memory", (driver{}).Name())
	}

	// OpenStore opens a store that holds Size keys.
	cfg := ratelimit.DefaultStoreConfig()
	cfg.Driver = "memory"
	s, err := ratelimit.OpenStore(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	total := 0
	for i := range s.(*Store).shards {
		total += s.(*Store).shards[i].max
	}

	if total != cfg.Size {
		t.Errorf("store holds %d keys, want %d", total, cfg.Size)
	}

	// Size must be at least 1, and the error is no typed-nil Store.
	cfg.Size = 0
	if s, err := ratelimit.OpenStore(t.Context(), cfg); s != nil || err == nil || err.Error() != "ratelimit: Size=0 must be at least 1" {
		t.Errorf("OpenStore with Size 0 = %v, %v", s, err)
	}
}
