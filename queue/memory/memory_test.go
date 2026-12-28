package memory

import (
	"slices"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/internal/queuetest"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/queue"
)

// clock is a fake clock the test moves on.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

// Now returns the clock's time.
func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

// Add moves the clock on by d.
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// TestConformance runs the store suite on the memory store, on a fake
// clock, and on the store the driver opens, on the real one.
func TestConformance(t *testing.T) {
	queuetest.Stores(t, map[string]func(t *testing.T) queuetest.Harness{
		"memory": func(t *testing.T) queuetest.Harness {
			c := &clock{now: time.Unix(1e9, 0)}

			return queuetest.Harness{Store: newStore(c.Now), Advance: c.Add}
		},
		"memory-driver": func(t *testing.T) queuetest.Harness {
			s, err := driver{}.Open(t.Context(), queue.DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}

			return queuetest.Harness{Store: s, Advance: time.Sleep}
		},
	})
}

// TestStopJob checks that a job its handler stops is kept as failed at once.
func TestStopJob(t *testing.T) {
	cfg := queue.DefaultConfig()
	cfg.Driver = "memory"
	queuetest.StopJob(t, cfg, nil)
}

// TestRegistered checks that importing the package registers memory.
func TestRegistered(t *testing.T) {
	if slices.Contains(testkit.Imported("queue"), "memory") {
		return
	}

	t.Fatalf("drivers %v lack memory", testkit.Imported("queue"))
}

// BenchmarkQueue runs the queue benchmarks on the memory driver.
func BenchmarkQueue(b *testing.B) {
	cfg := queue.DefaultConfig()
	cfg.Driver = "memory"
	queuetest.Bench(b, queuetest.BenchConfig(cfg))
}

// TestPushCap checks that the store holds at most 100,000 jobs: a Push past
// that adds none of its jobs.
func TestPushCap(t *testing.T) {
	s := newStore(time.Now)
	recs := make([]queue.Record, maxJobs-1)
	for i := range recs {
		recs[i] = queue.Record{Queue: "default", Name: "a", Payload: "{}"}
	}

	if err := s.Push(t.Context(), recs...); err != nil {
		t.Fatal(err)
	}

	err := s.Push(t.Context(), recs[:2]...)
	if err == nil || err.Error() != "queue: memory: holds 99999 jobs, and 2 more is over the most, 100000" {
		t.Errorf("Push past the cap = %v", err)
	}

	if err := s.Push(t.Context(), recs[0]); err != nil || len(s.jobs) != maxJobs {
		t.Errorf("Push to the cap = %v, %d jobs; want nil, %d", err, len(s.jobs), maxJobs)
	}
}
