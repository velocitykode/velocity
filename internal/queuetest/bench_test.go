package queuetest

import (
	"context"
	"flag"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/queue"
)

// benchOnce runs each benchmark of the test once.
func benchOnce(t *testing.T) {
	f := flag.Lookup("test.benchtime")
	saved := f.Value.String()
	t.Cleanup(func() { f.Value.Set(saved) })
	if err := f.Value.Set("1x"); err != nil {
		t.Fatal(err)
	}
}

// counting returns a bad store that counts its pushes in n and changes
// each with change, nil for none, then pushes it, or fails with err.
func counting(n *atomic.Int32, change func(r *queue.Record), err error) func() *bad {
	return func() *bad {
		return &bad{push: func(s queue.Store, ctx context.Context, recs ...queue.Record) error {
			n.Add(1)
			if err != nil {
				return err
			}

			if change != nil {
				for i := range recs {
					change(&recs[i])
				}
			}

			return s.Push(ctx, recs...)
		}}
	}
}

// TestBench checks that the benchmarks run on a store that gets nothing
// wrong, and each stops on a store that fails it.
func TestBench(t *testing.T) {
	benchOnce(t)

	// Each benchmark runs; Throughput pushes its 2000 jobs.
	var pushes atomic.Int32
	testing.Benchmark(func(b *testing.B) { Bench(b, BenchConfig(onBad(t, counting(&pushes, nil, nil)))) })
	if n := pushes.Load(); n < 2000 {
		t.Errorf("%d pushes, want 2000 or more", n)
	}

	// A store that refuses each push stops each benchmark at its first.
	pushes.Store(0)
	testing.Benchmark(func(b *testing.B) { Bench(b, BenchConfig(onBad(t, counting(&pushes, nil, errBroken)))) })
	if n := pushes.Load(); n != 4 {
		t.Errorf("%d refused pushes, want 4, one a benchmark", n)
	}

	// A store whose first claim finds nothing fails Job; one that drops the
	// delay fails IdlePoll.
	var claims atomic.Int32
	empty := func() *bad {
		return &bad{claim: func(s queue.Store, ctx context.Context, queues []string, leases map[string]time.Duration, n int) ([]queue.Record, error) {
			if claims.Add(1) == 1 {
				return nil, nil
			}

			return s.Claim(ctx, queues, leases, n)
		}}
	}
	testing.Benchmark(func(b *testing.B) { Bench(b, BenchConfig(onBad(t, empty))) })
	pushes.Store(0)
	testing.Benchmark(func(b *testing.B) {
		Bench(b, BenchConfig(onBad(t, counting(&pushes, func(r *queue.Record) { r.Delay = 0 }, nil))))
	})
	if claims.Load() == 0 || pushes.Load() == 0 {
		t.Errorf("%d claims, %d pushes", claims.Load(), pushes.Load())
	}
}

// TestBenchOpenNotices checks that the openers stop a benchmark when the
// queue, its logger or its database cannot be made.
func TestBenchOpenNotices(t *testing.T) {
	benchOnce(t)

	// A driver that is not there, then a database that is not there.
	cfg := queue.DefaultConfig()
	cfg.Driver = "nope"
	testing.Benchmark(func(b *testing.B) { Bench(b, BenchConfig(cfg)) })
	var opens atomic.Int32
	testing.Benchmark(func(b *testing.B) {
		Bench(b, BenchDB(func(testing.TB) string {
			opens.Add(1)

			return "queuetest-stub://x"
		}))
	})
	if opens.Load() != 4 {
		t.Errorf("%d databases opened, want 4, one a benchmark", opens.Load())
	}

	// A logger that cannot be made.
	replaceLog(t)
	testing.Benchmark(func(b *testing.B) { Bench(b, BenchConfig(onBad(t, nil))) })
}
