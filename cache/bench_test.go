package cache_test

import (
	"os"
	"testing"
	"time"

	"go.vel.build/velocity/cache"
	_ "go.vel.build/velocity/cache/memory"
	_ "go.vel.build/velocity/cache/redis"
	"go.vel.build/velocity/config"
)

// open returns a space for the benchmark's driver; redis needs
// CACHE_TEST_REDIS.
func open(b *testing.B, driver string) *cache.Space {
	b.Helper()
	cfg := cache.DefaultConfig()
	cfg.Driver, cfg.Prefix = driver, "bench"
	if driver == "redis" {
		addr := os.Getenv("CACHE_TEST_REDIS")
		if addr == "" {
			b.Skip("CACHE_TEST_REDIS is not set")
		}

		cfg.URL = config.NewSecret("redis://" + addr)
	}

	c, err := cache.New(b.Context(), cfg)
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() { _ = c.Close() })

	return c.Space("s")
}

// BenchmarkSet measures Set of a 64-byte value on each driver.
func BenchmarkSet(b *testing.B) {
	for _, driver := range []string{"memory", "redis"} {
		b.Run(driver, func(b *testing.B) {
			s := open(b, driver)
			value := make([]byte, 64)
			ctx := b.Context()
			for b.Loop() {
				if err := s.Set(ctx, "key", value, time.Minute); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkGet measures a hit of a 64-byte value on each driver.
func BenchmarkGet(b *testing.B) {
	for _, driver := range []string{"memory", "redis"} {
		b.Run(driver, func(b *testing.B) {
			s := open(b, driver)
			ctx := b.Context()
			if err := s.Set(ctx, "key", make([]byte, 64), time.Minute); err != nil {
				b.Fatal(err)
			}

			for b.Loop() {
				if v, ok, err := s.Get(ctx, "key"); !ok || err != nil || len(v) != 64 {
					b.Fatal(ok, err)
				}
			}
		})
	}
}

// BenchmarkCount measures Count on each driver.
func BenchmarkCount(b *testing.B) {
	for _, driver := range []string{"memory", "redis"} {
		b.Run(driver, func(b *testing.B) {
			s := open(b, driver)
			ctx := b.Context()
			for b.Loop() {
				if _, err := s.Count(ctx, "n", time.Minute); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
