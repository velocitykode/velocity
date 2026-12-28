package memory

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"testing"
	"time"

	"go.vel.build/velocity/cache"
	"go.vel.build/velocity/cache/internal/cachetest"
)

// TestMemoryLRU checks that the least recently used entry goes first when
// the bound is reached, and that a read counts as a use.
func TestMemoryLRU(t *testing.T) {
	ctx := t.Context()
	m := newStore(1 << 20)
	m.max = 3 * cost("k0", []byte("v"))
	for i := range 3 {
		_ = m.Set(ctx, "k"+strconv.Itoa(i), []byte("v"), time.Hour)
	}

	// Use k0, then add k3: k1 is the least recently used.
	_, _, _ = m.Get(ctx, "k0")
	_ = m.Set(ctx, "k3", []byte("v"), time.Hour)
	for key, want := range map[string]bool{"k0": true, "k1": false, "k2": true, "k3": true} {
		if _, ok, _ := m.Get(ctx, key); ok != want {
			t.Errorf("%s present = %v, want %v", key, ok, want)
		}
	}

	if m.used > m.max || m.used != 3*cost("k0", []byte("v")) {
		t.Errorf("used = %d, max = %d", m.used, m.max)
	}
}

// TestMemoryAccounting checks that the cost returns to zero once every entry
// is gone, through overwrite, delete, expiry and counts.
func TestMemoryAccounting(t *testing.T) {
	ctx := t.Context()
	clk := cachetest.NewClock()
	m := newStore(1 << 20)
	m.now = clk.Now
	_ = m.Set(ctx, "a", []byte("1"), time.Second)
	_ = m.Set(ctx, "a", []byte("1234"), time.Second)
	_ = m.Set(ctx, "b", []byte("x"), time.Second)
	_, _ = m.Incr(ctx, "c", time.Second)
	_, _ = m.Incr(ctx, "c", time.Second)
	_, _ = m.Incr(ctx, "d", time.Second)
	_, _ = m.Incr(ctx, "e", time.Second)
	if want := cost("a", []byte("1234")) + cost("b", []byte("x")); m.used != want {
		t.Errorf("used = %d, want %d", m.used, want)
	}

	if want := int64(3 * (1 + countCost)); m.countUsed != want {
		t.Errorf("countUsed = %d, want %d", m.countUsed, want)
	}

	// Delete, Set over a count, and expiry free everything.
	_ = m.Delete(ctx, "a")
	_ = m.Delete(ctx, "d")
	_ = m.Set(ctx, "e", []byte("v"), time.Second)
	clk.Add(time.Second)
	_, _, _ = m.Get(ctx, "b")
	_, _, _ = m.Get(ctx, "c")
	_, _, _ = m.Get(ctx, "e")
	if m.used != 0 || len(m.items) != 0 || m.lru.Len() != 0 || m.countUsed != 0 || len(m.counts) != 0 {
		t.Errorf("used = %d, items = %d, list = %d, countUsed = %d, counts = %d, want all 0", m.used, len(m.items), m.lru.Len(), m.countUsed, len(m.counts))
	}
}

// TestMemoryTooLarge checks that an entry over the whole bound is refused
// and leaves the others in place.
func TestMemoryTooLarge(t *testing.T) {
	ctx := t.Context()
	m := newStore(1000)
	_ = m.Set(ctx, "small", []byte("v"), time.Hour)
	if err := m.Set(ctx, "big", make([]byte, 1000), time.Hour); !errors.Is(err, cache.ErrTooLarge) || err.Error() != "cache: value too large: the entry alone is over MaxBytes" {
		t.Errorf("Set = %v, want cache.ErrTooLarge", err)
	}

	if _, ok, _ := m.Get(ctx, "small"); !ok {
		t.Error("small was evicted")
	}
}

// TestMemoryCountMax checks that a count at the largest int64 is refused,
// not wrapped.
func TestMemoryCountMax(t *testing.T) {
	ctx := t.Context()
	m := newStore(1 << 20)
	_, _ = m.Incr(ctx, "n", time.Hour)
	m.counts["n"].n = math.MaxInt64
	if _, err := m.Incr(ctx, "n", time.Hour); !errors.Is(err, errCountMax) {
		t.Errorf("Incr = %v, want errCountMax", err)
	}

	// A value at the largest whole number cannot count either.
	_ = m.Set(ctx, "v", []byte(strconv.FormatInt(math.MaxInt64, 10)), time.Hour)
	if _, err := m.Incr(ctx, "v", time.Hour); !errors.Is(err, errCountMax) {
		t.Errorf("Incr of a value at the largest = %v, want errCountMax", err)
	}
}

// TestMemoryCountFromValueFull checks that a value that would become a
// count stays a value when the count budget is full.
func TestMemoryCountFromValueFull(t *testing.T) {
	ctx := t.Context()
	m := newStore(1 << 20)
	m.countMax = 0
	_ = m.Set(ctx, "v", []byte("5"), time.Hour)
	if _, err := m.Incr(ctx, "v", time.Hour); !errors.Is(err, cache.ErrCountsFull) {
		t.Errorf("Incr = %v, want cache.ErrCountsFull", err)
	}

	if v, ok, _ := m.Get(ctx, "v"); !ok || string(v) != "5" {
		t.Errorf("value after a refused Incr = %q, %v, want 5", v, ok)
	}
}

// TestMemoryKeepsCopies checks that changing a slice after Set does not
// change the store.
func TestMemoryKeepsCopies(t *testing.T) {
	m := newStore(1 << 20)
	v := []byte("abc")
	_ = m.Set(t.Context(), "k", v, time.Hour)
	v[0] = 'X'
	if got, _, _ := m.Get(t.Context(), "k"); string(got) != "abc" {
		t.Errorf("Get = %q, want abc", got)
	}
}

// TestMemoryCountSurvivesFlood checks that Sets past MaxBytes never evict
// a live count: the sixth try still counts as the sixth.
func TestMemoryCountSurvivesFlood(t *testing.T) {
	c, _ := newCache(t, 64<<10)

	// Five failed logins.
	ctx := t.Context()
	logins := c.Space("login-attempts")
	for range 5 {
		if _, err := logins.Count(ctx, "jane@example.com", 15*time.Minute); err != nil {
			t.Fatal(err)
		}
	}

	// The attacker fills the cache through any feature that stores values.
	junk := c.Space("junk")
	for i := range 1000 {
		if err := junk.Set(ctx, strconv.Itoa(i), make([]byte, 100), time.Hour); err != nil {
			t.Fatal(err)
		}
	}

	// The sixth try counts as the sixth.
	if n, err := logins.Count(ctx, "jane@example.com", 15*time.Minute); n != 6 || err != nil {
		t.Errorf("Count after the flood = %d, %v, want 6", n, err)
	}
}

// TestMemoryCountBudget checks that a full count budget fails closed, keeps
// every live count, and makes room once counts expire, looking at most once
// per sweepEvery.
func TestMemoryCountBudget(t *testing.T) {
	ctx := t.Context()
	clk := cachetest.NewClock()
	key := func(i int) string { return fmt.Sprintf("p:s%02d:k", i) }
	m := newStore(countShare * 10 * int64(len(key(0))+countCost))
	m.now = clk.Now

	// Fill the budget: ten counts, each in a space of its own.
	for i := range 10 {
		if _, err := m.Incr(ctx, key(i), time.Minute); err != nil {
			t.Fatalf("count %d: %v", i, err)
		}
	}

	// A new count fails; the live ones go on counting.
	if _, err := m.Incr(ctx, key(98), time.Minute); !errors.Is(err, cache.ErrCountsFull) {
		t.Errorf("Incr on a full budget = %v, want cache.ErrCountsFull", err)
	}

	if n, err := m.Incr(ctx, key(0), time.Minute); n != 2 || err != nil {
		t.Errorf("Incr of a live count = %d, %v, want 2", n, err)
	}

	// Once they expire, a sweep makes room, but not twice within sweepEvery.
	clk.Add(time.Minute)
	if _, err := m.Incr(ctx, key(10), time.Minute); err != nil {
		t.Errorf("Incr after expiry = %v", err)
	}

	for i := 11; i < 20; i++ {
		_, _ = m.Incr(ctx, key(i), time.Second)
	}

	clk.Add(time.Second)
	m.swept = clk.Now()
	if _, err := m.Incr(ctx, key(99), time.Minute); !errors.Is(err, cache.ErrCountsFull) {
		t.Errorf("Incr within sweepEvery = %v, want cache.ErrCountsFull", err)
	}

	clk.Add(sweepEvery)
	if _, err := m.Incr(ctx, key(99), time.Minute); err != nil {
		t.Errorf("Incr after sweepEvery = %v", err)
	}
}

// TestMemorySpaceShare checks that one space fills only its share of the
// count budget, and another space goes on counting.
func TestMemorySpaceShare(t *testing.T) {
	ctx := t.Context()
	per := int64(len("p:a:k0")) + countCost
	m := newStore(countShare * spaceShare * 2 * per)

	// Space a holds two counts, its quarter; the third fails.
	for i := range 2 {
		if _, err := m.Incr(ctx, "p:a:k"+strconv.Itoa(i), time.Minute); err != nil {
			t.Fatalf("count %d: %v", i, err)
		}
	}

	if _, err := m.Incr(ctx, "p:a:k2", time.Minute); !errors.Is(err, cache.ErrCountsFull) {
		t.Errorf("Incr past the space's share = %v, want cache.ErrCountsFull", err)
	}

	// Space b still counts, and its share and the total are kept apart.
	if n, err := m.Incr(ctx, "p:b:k0", time.Minute); n != 1 || err != nil {
		t.Errorf("Incr in another space = %d, %v, want 1", n, err)
	}

	if m.spaceUsed["p:a"] != 2*per || m.spaceUsed["p:b"] != per || m.countUsed != 3*per {
		t.Errorf("spaceUsed = %v, countUsed = %d", m.spaceUsed, m.countUsed)
	}

	// Deleting frees the space's share, and an empty space is forgotten.
	_ = m.Delete(ctx, "p:b:k0")
	if _, ok := m.spaceUsed["p:b"]; ok {
		t.Error("an empty space is still tracked")
	}
}

// TestSpaceOf checks how a full key maps to its space.
func TestSpaceOf(t *testing.T) {
	for key, want := range map[string]string{"cache:s:k": "cache:s", "cache:s:a:b": "cache:s", "cache:s": "", "bare": ""} {
		if got := spaceOf(key); got != want {
			t.Errorf("spaceOf(%q) = %q, want %q", key, got, want)
		}
	}
}

// TestMemoryCountOverMax checks that Count on a bound too small for one
// count fails, rather than count 1 for ever.
func TestMemoryCountOverMax(t *testing.T) {
	m := newStore(100)
	for range 2 {
		if _, err := m.Incr(t.Context(), "k", time.Minute); !errors.Is(err, cache.ErrCountsFull) {
			t.Fatalf("Incr = %v, want cache.ErrCountsFull", err)
		}
	}
}

// TestMemorySweepSkipped checks that a share full of live counts is swept
// once, then not again until one of them may have expired.
func TestMemorySweepSkipped(t *testing.T) {
	ctx := t.Context()
	clk := cachetest.NewClock()
	per := int64(len("p:a:k0")) + countCost
	m := newStore(countShare * spaceShare * per)
	m.now = clk.Now
	_, _ = m.Incr(ctx, "p:a:k0", time.Hour)

	// The first refusal sweeps and finds nothing.
	if _, err := m.Incr(ctx, "p:a:k1", time.Hour); !errors.Is(err, cache.ErrCountsFull) {
		t.Fatalf("Incr = %v, want cache.ErrCountsFull", err)
	}

	first := m.swept

	// Past sweepEvery, but before any count expires: no sweep.
	clk.Add(2 * sweepEvery)
	_, _ = m.Incr(ctx, "p:a:k1", time.Hour)
	if m.swept != first {
		t.Error("swept again before any count could expire")
	}

	// Once the count expires, the sweep runs and makes room.
	clk.Add(time.Hour)
	if n, err := m.Incr(ctx, "p:a:k1", time.Hour); n != 1 || err != nil {
		t.Errorf("Incr after expiry = %d, %v, want 1", n, err)
	}
}
