// Package cachetest is the suite every cache driver passes. Only the
// drivers' tests import it.
package cachetest

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/cache"
)

// Clock is a fake clock that tests move by hand. Many goroutines can use
// one at once.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// NewClock returns a clock at a fixed time.
func NewClock() *Clock { return &Clock{t: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)} }

// Now returns the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

// Add moves the clock by d.
func (c *Clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// tb is the part of a test's T the suite uses, so a recorder can stand in
// for it in the suite's own tests.
type tb interface {
	Helper()
	Context() context.Context
	Error(args ...any)
	Errorf(format string, args ...any)
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

// Harness is one driver under the suite.
type Harness struct {
	// Store is a fresh store for one test.
	Store cache.Store
	// Advance moves time on by d for the store.
	Advance func(d time.Duration)
	// Prefix is unique to the test, so runs on a shared server never meet.
	Prefix string
}

// cache returns a cache over h's store with h's prefix plus suffix, and the
// given default TTL, or an hour for 0.
func (h Harness) cache(t tb, suffix string, ttl time.Duration) *cache.Cache {
	t.Helper()
	c, err := cache.NewStore(cache.Config{Prefix: h.Prefix + suffix, TTL: cmp.Or(ttl, time.Hour)}, h.Store)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// Run runs the suite against each driver in drivers, by name: each func
// returns a fresh harness for one test.
func Run(t *testing.T, drivers map[string]func(t *testing.T) Harness) {
	suite := map[string]func(t tb, h Harness){
		"SetGetDelete": testSetGetDelete,
		"TTL":          testTTL,
		"Remember":     testRememberOnce,
		"CountAtomic":  testCountAtomic,
		"CountWindow":  testCountWindow,
		"Isolation":    testIsolation,
		"Limits":       testLimits,
		"QuietErrors":  testQuietErrors,
	}

	for name, open := range drivers {
		t.Run(name, func(t *testing.T) {
			for test, run := range suite {
				t.Run(test, func(t *testing.T) { run(t, open(t)) })
			}
		})
	}
}

// get reads key and fails the test on an error.
func get(t tb, s *cache.Space, key string) ([]byte, bool) {
	t.Helper()
	v, ok, err := s.Get(t.Context(), key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	return v, ok
}

// set writes key and fails the test on an error.
func set(t tb, s *cache.Space, key string, v []byte, ttl time.Duration) {
	t.Helper()
	if err := s.Set(t.Context(), key, v, ttl); err != nil {
		t.Fatalf("Set: %v", err)
	}
}

// wantIs fails the test when err is not target; format and args name the
// call.
func wantIs(t tb, err, target error, format string, args ...any) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Errorf("%s: error %v, want %v", fmt.Sprintf(format, args...), err, target)
	}
}

// unreached returns a Remember fn that fails the test if it runs.
func unreached(t tb) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		t.Error("Remember ran fn for a bad key")

		return "", nil
	}
}

// testSetGetDelete checks writes, reads, overwrites and deletes, with binary
// and empty values.
func testSetGetDelete(t tb, h Harness) {
	s := h.cache(t, "", 0).Space("sgd")
	if _, ok := get(t, s, "a"); ok {
		t.Fatal("Get of a missing key found it")
	}

	// Write, overwrite and read back, binary bytes included.
	bin := []byte("\x00\r\n$-1\r\n*2\r\n\xff")
	set(t, s, "a", []byte("one"), time.Minute)
	set(t, s, "a", bin, time.Minute)
	if v, ok := get(t, s, "a"); !ok || !bytes.Equal(v, bin) {
		t.Errorf("Get = %q, %v, want %q", v, ok, bin)
	}

	// An empty value is a hit.
	set(t, s, "empty", nil, time.Minute)
	if v, ok := get(t, s, "empty"); !ok || len(v) != 0 {
		t.Errorf("Get of empty = %q, %v, want hit", v, ok)
	}

	// Changing what Get returned does not change the store.
	v, _ := get(t, s, "a")
	v[0] = 'X'
	if again, _ := get(t, s, "a"); !bytes.Equal(again, bin) {
		t.Errorf("store changed through a returned slice: %q", again)
	}

	// Delete, and delete again.
	for range 2 {
		if err := s.Delete(t.Context(), "a"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}

	if _, ok := get(t, s, "a"); ok {
		t.Error("Get after Delete found it")
	}
}

// testTTL checks that a value ends after its ttl, that ttl 0 means the
// default, and that a negative ttl is refused.
func testTTL(t tb, h Harness) {
	s := h.cache(t, "", 150*time.Millisecond).Space("ttl")
	set(t, s, "short", []byte("v"), 50*time.Millisecond)
	set(t, s, "default", []byte("v"), 0)
	set(t, s, "long", []byte("v"), time.Minute)

	// Past the short ttl only.
	h.Advance(80 * time.Millisecond)
	if _, ok := get(t, s, "short"); ok {
		t.Error("short is still there after its ttl")
	}

	if _, ok := get(t, s, "default"); !ok {
		t.Error("default ended before the default TTL")
	}

	// Past the default TTL.
	h.Advance(100 * time.Millisecond)
	if _, ok := get(t, s, "default"); ok {
		t.Error("default is still there after the default TTL")
	}

	if _, ok := get(t, s, "long"); !ok {
		t.Error("long ended early")
	}

	err := s.Set(t.Context(), "neg", []byte("v"), -time.Second)
	wantIs(t, err, cache.ErrTTL, "Set with a negative ttl")
}

// testRememberOnce checks that many callers on one missing key run fn once
// and all get its value, then later callers read the stored value.
func testRememberOnce(t tb, h Harness) {
	s := h.cache(t, "", 0).Space("rem")
	var runs atomic.Int64
	fn := func(context.Context) (string, error) {
		runs.Add(1)
		time.Sleep(20 * time.Millisecond)

		return "computed", nil
	}

	// Start every caller at once.
	var wg sync.WaitGroup
	var bad atomic.Int64
	start := make(chan struct{})
	for range 200 {
		wg.Go(func() {
			<-start
			v, err := cache.Remember(t.Context(), s, "k", time.Minute, cache.String, fn)
			if v != "computed" || err != nil {
				bad.Add(1)
			}
		})
	}

	close(start)
	wg.Wait()
	if runs.Load() != 1 || bad.Load() != 0 {
		t.Errorf("runs = %d, bad = %d, want 1, 0", runs.Load(), bad.Load())
	}

	// The value is stored.
	if v, ok := get(t, s, "k"); !ok || string(v) != "computed" {
		t.Errorf("stored = %q, %v", v, ok)
	}
}

// testCountAtomic checks that counts from many goroutines are each handed
// out once.
func testCountAtomic(t tb, h Harness) {
	s := h.cache(t, "", 0).Space("count")
	const workers, each = 50, 40
	seen := make([]atomic.Int32, workers*each+1)
	var wg sync.WaitGroup
	var bad atomic.Int64
	for range workers {
		wg.Go(func() {
			for range each {
				n, err := s.Count(t.Context(), "k", time.Minute)
				if err != nil || n < 1 || n > workers*each {
					bad.Add(1)

					continue
				}

				seen[n].Add(1)
			}
		})
	}

	wg.Wait()
	for n := 1; n <= workers*each; n++ {
		if seen[n].Load() != 1 {
			t.Fatalf("count %d handed out %d times (bad %d)", n, seen[n].Load(), bad.Load())
		}
	}
}

// testCountWindow checks the fixed window: it starts at the first Count,
// later counts do not move its end, and a Count after it starts at one.
func testCountWindow(t tb, h Harness) {
	s := h.cache(t, "", 0).Space("window")
	count := func(want int64) {
		t.Helper()
		if n, err := s.Count(t.Context(), "k", 150*time.Millisecond); n != want || err != nil {
			t.Fatalf("Count = %d, %v, want %d", n, err, want)
		}
	}

	count(1)
	h.Advance(90 * time.Millisecond)
	count(2)
	h.Advance(90 * time.Millisecond)
	count(1)

	// The count reads back as decimal text.
	if v, ok := get(t, s, "k"); !ok || string(v) != "1" {
		t.Errorf("Get of a count = %q, %v, want 1", v, ok)
	}

	// A window must be above zero.
	_, err := s.Count(t.Context(), "k", 0)
	wantIs(t, err, cache.ErrTTL, "Count with window 0")

	// A value that is a whole number counts on, keeping its expiry.
	set(t, s, "num", []byte("5"), 100*time.Millisecond)
	if n, err := s.Count(t.Context(), "num", time.Hour); n != 6 || err != nil {
		t.Errorf("Count of a number value = %d, %v, want 6", n, err)
	}

	h.Advance(150 * time.Millisecond)
	if _, ok := get(t, s, "num"); ok {
		t.Error("a count from a value outlived the value's expiry")
	}

	// A value that is not a count, as redis reads one, is refused.
	for _, v := range []string{"abc", "+5", "05", "-0", " 5", ""} {
		set(t, s, "text", []byte(v), time.Minute)
		if _, err := s.Count(t.Context(), "text", time.Minute); err == nil {
			t.Errorf("Count of the value %q succeeded", v)
		}
	}
}

// testIsolation checks that prefixes and spaces keep the same key apart, and
// that a colon in a key cannot reach another space.
func testIsolation(t tb, h Harness) {
	a, b := h.cache(t, "a", 0), h.cache(t, "b", 0)
	set(t, a.Space("s"), "k", []byte("a/s"), time.Minute)
	set(t, b.Space("s"), "k", []byte("b/s"), time.Minute)
	set(t, a.Space("t"), "k", []byte("a/t"), time.Minute)
	for _, tc := range []struct {
		s    *cache.Space
		want string
	}{{a.Space("s"), "a/s"}, {b.Space("s"), "b/s"}, {a.Space("t"), "a/t"}} {
		if v, _ := get(t, tc.s, "k"); string(v) != tc.want {
			t.Errorf("got %q, want %q", v, tc.want)
		}
	}

	// A key may hold a colon, but a space name may not, so s + "t:k" never
	// equals space "s:t" + "k".
	set(t, a.Space("s"), "t:k", []byte("colon"), time.Minute)
	_, _, err := a.Space("s:t").Get(t.Context(), "k")
	wantIs(t, err, cache.ErrKey, "space with a colon")

	if v, _ := get(t, a.Space("t"), "k"); string(v) != "a/t" {
		t.Errorf("space t changed: %q", v)
	}
}

// testLimits checks the value and key limits on every call.
func testLimits(t tb, h Harness) {
	c := h.cache(t, "", 0)
	s := c.Space("lim")
	ctx := t.Context()

	// The largest value fits; one byte more does not.
	big := bytes.Repeat([]byte{'v'}, cache.MaxValue)
	set(t, s, "big", big, time.Minute)
	if v, _ := get(t, s, "big"); len(v) != cache.MaxValue {
		t.Errorf("big read back as %d bytes", len(v))
	}

	err := s.Set(ctx, "big", append(big, 'v'), time.Minute)
	wantIs(t, err, cache.ErrTooLarge, "Set over cache.MaxValue")

	// A 250-byte key fits; each bad key fails every call.
	set(t, s, strings.Repeat("k", 250), []byte("v"), time.Minute)
	bad := []string{"", strings.Repeat("k", 251), "a\r\nFLUSHALL", "a\x00", "tab\t", "del\x7f"}
	for _, key := range bad {
		_, _, gerr := s.Get(ctx, key)
		serr := s.Set(ctx, key, []byte("v"), 0)
		derr := s.Delete(ctx, key)
		_, cerr := s.Count(ctx, key, time.Minute)
		_, rerr := cache.Remember(ctx, s, key, 0, cache.String, unreached(t))
		for _, err := range []error{gerr, serr, derr, cerr, rerr} {
			wantIs(t, err, cache.ErrKey, "key %q", key)
		}
	}

	// A bad space name fails every call too.
	for _, name := range bad[:4] {
		_, _, err := c.Space(name).Get(ctx, "k")
		wantIs(t, err, cache.ErrKey, "space %q", name)
	}
}

// testQuietErrors checks that no error quotes the key or the value.
func testQuietErrors(t tb, h Harness) {
	s := h.cache(t, "", 0).Space("quiet")
	ctx := t.Context()
	key, value := "jane@example.com", "s3cr3t-value"
	set(t, s, key, []byte(value), time.Minute)
	_, cerr := s.Count(ctx, key, time.Minute)
	serr := s.Set(ctx, key+"\n", []byte(value), 0)
	terr := s.Set(ctx, key, bytes.Repeat([]byte(value), cache.MaxValue/len(value)+1), 0)
	for _, err := range []error{cerr, serr, terr} {
		if err == nil || strings.Contains(err.Error(), "jane") || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("error %v quotes the key or value, or is nil", err)
		}
	}
}
