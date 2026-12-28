package redis

import (
	"crypto/rand"
	"os"
	"testing"
	"time"

	"go.vel.build/velocity/cache"
	"go.vel.build/velocity/cache/internal/cachetest"
	"go.vel.build/velocity/config"
)

// redisConfig returns the default config for the redis server at url.
func redisConfig(url string) cache.Config {
	cfg := cache.DefaultConfig()
	cfg.Driver, cfg.URL = "redis", config.NewSecret(url)

	return cfg
}

// redisAddr names the real server the suite also runs against, such as
// 127.0.0.1:55001. Unset, those runs skip.
var redisAddr = os.Getenv("CACHE_TEST_REDIS")

// TestConformance runs the driver suite on the redis store: on a fake
// server with a fake clock, and on the real server with real time.
func TestConformance(t *testing.T) {
	cachetest.Run(t, map[string]func(t *testing.T) cachetest.Harness{
		"redis-fake": func(t *testing.T) cachetest.Harness {
			clk := cachetest.NewClock()

			return cachetest.Harness{Store: openRedis(t, "redis://"+startFake(t, clk)), Advance: clk.Add, Prefix: "t"}
		},
		"redis": func(t *testing.T) cachetest.Harness {
			if redisAddr == "" {
				t.Skip("CACHE_TEST_REDIS is not set")
			}

			return cachetest.Harness{Store: openRedis(t, "redis://"+redisAddr), Advance: time.Sleep, Prefix: "t" + rand.Text()[:10]}
		},
	})
}

// openRedis returns a store for url, closed when the test ends.
func openRedis(t testing.TB, url string) *store {
	t.Helper()
	r, err := newStore(config.NewSecret(url))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = r.Close() })

	return r
}
