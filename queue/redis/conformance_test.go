package redis

import (
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/queuetest"
	"go.vel.build/velocity/internal/resp"
	"go.vel.build/velocity/queue"
)

// redisURL names the real server the suite also runs against, such as
// redis://127.0.0.1:6379/15. Unset, those runs skip.
var redisURL = os.Getenv("REDIS_TEST_URL")

// testConfig returns the driver's settings for url under a new prefix. On
// the real server it deletes the prefix's keys when t ends.
func testConfig(t testing.TB, url string) queue.Config {
	cfg := queue.DefaultConfig()
	cfg.Driver, cfg.URL, cfg.Prefix = "redis", config.NewSecret(url), "qt"+strings.ToLower(rand.Text()[:10])
	if url == redisURL {
		t.Cleanup(func() {
			del := resp.AppendCommand(nil, "EVAL", `for _, k in ipairs(redis.call('KEYS', ARGV[1] .. ':*')) do redis.call('DEL', k) end`, "0", cfg.Prefix)
			o, _ := options(url)
			p := resp.NewPool(o)
			defer p.Close()
			p.Do(context.Background(), del, 1)
		})
	}

	return cfg
}

// openStore returns the driver's store for url under a new prefix,
// failing t on an error.
func openStore(t testing.TB, url string) *store {
	t.Helper()
	s, err := driver{}.Open(t.Context(), testConfig(t, url))
	if err != nil {
		t.Fatal(err)
	}

	return s.(*store)
}

// TestConformance runs the store suite on a fake server with a fake clock,
// and on the real server with real time.
func TestConformance(t *testing.T) {
	queuetest.Stores(t, map[string]func(t *testing.T) queuetest.Harness{
		"redis-fake": func(t *testing.T) queuetest.Harness {
			f := startFake(t)

			return queuetest.Harness{Store: openStore(t, "redis://"+f.addr), Advance: f.advance}
		},
		"redis": func(t *testing.T) queuetest.Harness {
			if redisURL == "" {
				t.Skip("REDIS_TEST_URL is not set")
			}

			return queuetest.Harness{Store: openStore(t, redisURL), Advance: time.Sleep}
		},
	})
}

// TestStopJob checks that a job its handler stops is kept as failed at
// once, on the fake server and on the real one.
func TestStopJob(t *testing.T) {
	t.Run("redis-fake", func(t *testing.T) { queuetest.StopJob(t, testConfig(t, "redis://"+startFake(t).addr), nil) })
	t.Run("redis", func(t *testing.T) {
		if redisURL == "" {
			t.Skip("REDIS_TEST_URL is not set")
		}

		queuetest.StopJob(t, testConfig(t, redisURL), nil)
	})
}

// BenchmarkQueue runs the queue benchmarks on the real server, each
// benchmark under a new prefix whose keys it deletes.
func BenchmarkQueue(b *testing.B) {
	if redisURL == "" {
		b.Skip("REDIS_TEST_URL is not set")
	}

	queuetest.Bench(b, func(b *testing.B) func() *queue.Queue {
		return queuetest.BenchConfig(testConfig(b, redisURL))(b)
	})
}
