package memory

import (
	"testing"

	"go.vel.build/velocity/cache/internal/cachetest"
)

// TestConformance runs the driver suite on the memory store with a fake
// clock.
func TestConformance(t *testing.T) {
	cachetest.Run(t, map[string]func(t *testing.T) cachetest.Harness{
		"memory": func(t *testing.T) cachetest.Harness {
			clk := cachetest.NewClock()
			m := newStore(64 << 20)
			m.now = clk.Now

			return cachetest.Harness{Store: m, Advance: clk.Add, Prefix: "t"}
		},
	})
}
