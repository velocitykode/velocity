package memory

import (
	"hash/maphash"
	"math"
	"math/rand/v2"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/ratelimit"
)

// t0 is the start time of the tests that set the clock by hand.
var t0 = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

// take calls m.Take and fails the test on an error.
func take(t *testing.T, m *Store, key string, now time.Time, l ratelimit.Limit) time.Duration {
	t.Helper()
	wait, err := m.Take(t.Context(), key, now, l)
	if err != nil {
		t.Fatal(err)
	}

	return wait
}

// stepper is one key's TAT run through Limit.Step, as a store keeps it.
type stepper struct {
	l       ratelimit.Limit
	tat     int64
	started bool
}

// take returns the wait at now, and keeps the new TAT when it is 0.
func (s *stepper) take(t *testing.T, now int64) int64 {
	t.Helper()
	if !s.started {
		s.tat, s.started = now, true
	}

	tat, wait, err := s.l.Step(s.tat, now)
	if err != nil {
		t.Fatal(err)
	}

	if wait == 0 {
		s.tat = tat
	}

	return wait
}

// A Store answers as Limit.Step on random request sequences, steps of 0 to
// 2 intervals with a few backward ones, on nanoseconds since 1970.
func TestMatchesStep(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for run := range 500 {
		l := ratelimit.Limit{Rate: 1 + r.IntN(7), Per: time.Duration(1 + r.IntN(50)), Burst: 1 + r.IntN(6)}
		interval := int64(l.Per)/int64(l.Rate) + 1
		m := mem(t, 4)
		ref := &stepper{l: l}
		now := int64(0)
		for k := range 200 {
			// Step by 0 to 2 intervals, sometimes backwards.
			d := r.Int64N(2*interval + 1)
			if r.IntN(20) == 0 {
				d = -d
			}

			now += d
			if got, want := take(t, m, "k", epoch.Add(time.Duration(now)), l), ref.take(t, now); int64(got) != want {
				t.Fatalf("run %d step %d %+v at %d: wait %d, Step wait %d", run, k, l, now, got, want)
			}
		}
	}
}

// A Store keeps each TAT as nanoseconds since 1970, as ratelimit.Store
// says, whatever monotonic reading now carries.
func TestTATSince1970(t *testing.T) {
	m := mem(t, 1)
	l := ratelimit.Limit{Rate: 1, Per: time.Second, Burst: 1}
	now := time.Now()
	take(t, m, "k", now, l)
	s := &m.shards[0]
	if got, want := s.tats[maphash.String(m.seed, "k")], now.UnixNano()+int64(time.Second); got != want {
		t.Errorf("TAT = %d, want %d", got, want)
	}
}

// Take refuses each bad limit, and a Store read at the end of its range
// refuses every request.
func TestTakeEdges(t *testing.T) {
	for _, l := range []ratelimit.Limit{{}, {Rate: 1, Per: time.Second}, {Rate: 1, Per: time.Hour, Burst: math.MaxInt}} {
		if _, err := mem(t, 1).Take(t.Context(), "k", t0, l); err == nil {
			t.Errorf("Take(%+v) = nil error", l)
		}
	}

	m := mem(t, 1)
	l := ratelimit.Limit{Rate: 1, Per: time.Hour, Burst: 1}
	far := epoch.Add(time.Duration(math.MaxInt64))
	for range 3 {
		if w := take(t, m, "k", far.Add(time.Hour), l); w != time.Duration(math.MaxInt64) {
			t.Fatalf("far future wait = %v", w)
		}
	}
}

// Keys do not share a limit: each of many keys, interleaved, answers as its
// own run of Limit.Step, with a few steps back in time.
func TestKeysIndependent(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	l := ratelimit.Limit{Rate: 3, Per: 30, Burst: 2}
	m := mem(t, 100)
	refs := map[string]*stepper{}
	now := t0.UnixNano()
	for k := range 20_000 {
		key := strconv.Itoa(r.IntN(50))
		if refs[key] == nil {
			refs[key] = &stepper{l: l}
		}

		// Step on by 0 to 3ns, and now and then back by up to 20ns.
		now += r.Int64N(4)
		if r.IntN(50) == 0 {
			now -= r.Int64N(21)
		}

		if got, want := take(t, m, key, time.Unix(0, now), l), refs[key].take(t, now); int64(got) != want {
			t.Fatalf("step %d key %s: wait %v, want %v", k, key, got, want)
		}
	}
}

// count returns the entries in m.
func (m *Store) count() int {
	n := 0
	for i := range m.shards {
		s := &m.shards[i]
		s.mu.Lock()
		n += len(s.tats)
		s.mu.Unlock()
	}

	return n
}

// New splits size across the shards exactly, and refuses size < 1.
func TestNew(t *testing.T) {
	for _, size := range []int{1, 2, 63, 64, 65, 1023, 1024, 2047, 2048, 65_535, 100_000, 1 << 30} {
		m := mem(t, size)
		sum := 0
		for i := range m.shards {
			s := &m.shards[i]
			if s.tats != nil && s.max < min(size, perShard) {
				t.Errorf("size %d: a shard in use holds %d", size, s.max)
			}

			sum += s.max
		}

		if sum != size {
			t.Errorf("size %d: shards hold %d", size, sum)
		}
	}

	if m, err := New(0); m != nil || err == nil || err.Error() != "ratelimit: Size=0 must be at least 1" {
		t.Errorf("New(0) = %v, %v", m, err)
	}
}

// mem returns a Store that holds size keys.
func mem(tb testing.TB, size int) *Store {
	tb.Helper()
	m, err := New(size)
	if err != nil {
		tb.Fatal(err)
	}

	return m
}

// A full store holds its bound, and drops an expired or nearly free key
// before a key that is held back.
func TestMemoryBound(t *testing.T) {
	l := ratelimit.Limit{Rate: 1, Per: time.Second, Burst: 1}
	for _, size := range []int{1, 7, 64, 1023, 1024, 5000} {
		m := mem(t, size)
		for i := range 10 * size {
			take(t, m, strconv.Itoa(i), t0, l)
			if n := m.count(); n > size {
				t.Fatalf("size %d: %d entries after %d keys", size, n, i+1)
			}
		}
	}

	// One shard of max 8 holds a held-back key whose TAT is an hour out.
	m := mem(t, 8)
	slow := ratelimit.Limit{Rate: 1, Per: time.Hour, Burst: 1}
	take(t, m, "held", t0, slow)

	// Endless new keys, each one interval out, never push it out: every
	// sample of 8 from the full shard holds a key with an earlier TAT.
	for i := range 10_000 {
		take(t, m, "new"+strconv.Itoa(i), t0, l)
	}

	if w := take(t, m, "held", t0, slow); w == 0 {
		t.Fatal("held-back key was dropped by new keys")
	}
}

// A key held back while new keys fill less than the store keeps its state;
// a store filled past size may give it a fresh burst, as Store says.
func TestMemoryHeldKey(t *testing.T) {
	l := ratelimit.Limit{Rate: 1, Per: time.Hour, Burst: 1}
	m := mem(t, 10_000)
	take(t, m, "victim", t0, l)
	for i := range 9_000 {
		take(t, m, "flood"+strconv.Itoa(i), t0.Add(time.Duration(i)), l)
	}

	if w := take(t, m, "victim", t0.Add(time.Minute), l); w != 59*time.Minute {
		t.Fatalf("victim wait after 9,000 new keys = %v, want 59m", w)
	}
}

// Many goroutines on one key at one instant get exactly Burst through, and
// on many keys exactly Burst each.
func TestConcurrentSameInstant(t *testing.T) {
	l := ratelimit.Limit{Rate: 1, Per: time.Hour, Burst: 100}
	m := mem(t, 10_000)
	var one atomic.Int64
	counts := make([]atomic.Int64, 50)
	var wg sync.WaitGroup
	for g := range 64 {
		wg.Go(func() {
			for i := range 500 {
				if w, _ := m.Take(t.Context(), "one", t0, l); w == 0 {
					one.Add(1)
				}

				k := (g + i) % len(counts)
				if w, _ := m.Take(t.Context(), "key"+strconv.Itoa(k), t0, l); w == 0 {
					counts[k].Add(1)
				}
			}
		})
	}

	wg.Wait()
	if n := one.Load(); n != 100 {
		t.Errorf("one key admitted %d, want 100", n)
	}

	for k := range counts {
		if n := counts[k].Load(); n != 100 {
			t.Errorf("key%d admitted %d, want 100", k, n)
		}
	}
}

// Many goroutines on one key while a shared fake clock moves admit no more
// than Burst plus one per interval elapsed.
func TestConcurrentMovingClock(t *testing.T) {
	l := ratelimit.Limit{Rate: 1, Per: time.Microsecond, Burst: 10}
	m := mem(t, 10)
	var clock, admitted atomic.Int64
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			for range 2000 {
				now := clock.Add(7)
				if w, _ := m.Take(t.Context(), "k", time.Unix(0, now), l); w == 0 {
					admitted.Add(1)
				}
			}
		})
	}

	wg.Wait()

	// The last request ran at most at clock; the first at 7.
	elapsed := clock.Load()
	allowed := int64(l.Burst) + elapsed/int64(time.Microsecond)
	if n := admitted.Load(); n > allowed || n < int64(l.Burst) {
		t.Fatalf("admitted %d in %dns, want %d..%d", n, elapsed, l.Burst, allowed)
	}
}

// BenchmarkTake measures one Take on one key in a Store.
func BenchmarkTake(b *testing.B) {
	m := mem(b, 100_000)
	ctx := b.Context()
	now := time.Now()
	for b.Loop() {
		m.Take(ctx, "203.0.113.7", now, ratelimit.Limit{Rate: 1 << 30, Per: time.Nanosecond, Burst: 1 << 30})
	}
}

// heap returns the live heap after a GC.
func heap() uint64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	return ms.HeapAlloc
}

// An attacker that sends millions of distinct keys, each 64 bytes, leaves a
// Store at its bound of keys, and its heap stops growing.
func TestMemoryKeyFloodBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("millions of keys")
	}

	const size, attack = 100_000, 10_000_000
	l := ratelimit.Limit{Rate: 1, Per: time.Minute, Burst: 5}
	before := heap()
	m := mem(t, size)
	pad := []byte("attacker-key-padding-padding-padding-padding-padding-padding")
	key := make([]byte, 0, 64)

	// Send the keys, measuring at checkpoints.
	marks := map[int]uint64{}
	for i := range attack {
		k := strconv.AppendInt(append(key[:0], pad...), int64(i), 10)
		m.Take(t.Context(), string(k), t0.Add(time.Duration(i)), l)
		switch i + 1 {
		case size, 1_000_000, 3_000_000, attack:
			marks[i+1] = heap() - before
			t.Logf("%d keys sent: %d entries, heap %d B (%.1f B per entry)", i+1, m.count(), marks[i+1], float64(marks[i+1])/size)
		}
	}

	// The bound holds, and the heap after 10M keys is within a quarter of
	// that after 1M.
	if n := m.count(); n > size {
		t.Fatalf("%d entries, bound %d", n, size)
	}

	if marks[attack] > marks[1_000_000]*5/4 {
		t.Fatalf("heap grew from %d B at 1M keys to %d B at %d", marks[1_000_000], marks[attack], attack)
	}

	runtime.KeepAlive(m)
}
