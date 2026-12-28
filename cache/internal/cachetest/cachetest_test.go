package cachetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/cache"
)

// errBroken is the error a broken store returns.
var errBroken = errors.New("broken")

// entry is one value in a mapStore and when it ends.
type entry struct {
	v   []byte
	end time.Time
}

// mapStore is a correct Store on a fake clock; the bad stores change it.
type mapStore struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[string]entry
}

// newMapStore returns an empty mapStore on clk.
func newMapStore(clk *Clock) *mapStore {
	return &mapStore{now: clk.Now, m: map[string]entry{}}
}

// live returns the entry for key while it has not ended. The caller holds
// mu.
func (s *mapStore) live(key string) (entry, bool) {
	e, ok := s.m[key]
	if !ok || !s.now().Before(e.end) {
		return entry{}, false
	}

	return e, true
}

// Get returns a copy of the value for key.
func (s *mapStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.live(key)
	if !ok {
		return nil, false, nil
	}

	return bytes.Clone(e.v), true, nil
}

// Set keeps a copy of value for key until ttl passes.
func (s *mapStore) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[key] = entry{v: bytes.Clone(value), end: s.now().Add(ttl)}

	return nil
}

// Delete removes key.
func (s *mapStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)

	return nil
}

// Incr adds one to key, refusing a value that is not a count as redis does.
func (s *mapStore) Incr(_ context.Context, key string, window time.Duration) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// A missing key starts the window at one.
	e, ok := s.live(key)
	if !ok {
		s.m[key] = entry{v: []byte("1"), end: s.now().Add(window)}

		return 1, nil
	}

	// A count must be plain decimal text.
	if !isCount(e.v) {
		return 0, errors.New("value is not a count")
	}

	n, _ := strconv.ParseInt(string(e.v), 10, 64)
	s.m[key] = entry{v: strconv.AppendInt(nil, n+1, 10), end: e.end}

	return n + 1, nil
}

// badStore is a mapStore with some of its methods swapped for wrong ones.
type badStore struct {
	*mapStore
	get  func(s *mapStore, key string) ([]byte, bool, error)
	set  func(s *mapStore, key string, v []byte, ttl time.Duration) error
	del  func(s *mapStore, key string) error
	incr func(s *mapStore, key string, window time.Duration) (int64, error)
}

// Get runs the swapped get, or the mapStore's.
func (b *badStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if b.get == nil {
		return b.mapStore.Get(ctx, key)
	}

	return b.get(b.mapStore, key)
}

// Set runs the swapped set, or the mapStore's.
func (b *badStore) Set(ctx context.Context, key string, v []byte, ttl time.Duration) error {
	if b.set == nil {
		return b.mapStore.Set(ctx, key, v, ttl)
	}

	return b.set(b.mapStore, key, v, ttl)
}

// Delete runs the swapped del, or the mapStore's.
func (b *badStore) Delete(ctx context.Context, key string) error {
	if b.del == nil {
		return b.mapStore.Delete(ctx, key)
	}

	return b.del(b.mapStore, key)
}

// Incr runs the swapped incr, or the mapStore's.
func (b *badStore) Incr(ctx context.Context, key string, window time.Duration) (int64, error) {
	if b.incr == nil {
		return b.mapStore.Incr(ctx, key, window)
	}

	return b.incr(b.mapStore, key, window)
}

// recorder stands in for a test's T and keeps the failures it is told of.
type recorder struct {
	ctx  context.Context
	mu   sync.Mutex
	msgs []string
}

// Helper does nothing; the recorder has no call stack to trim.
func (r *recorder) Helper() {}

// Context returns the real test's context.
func (r *recorder) Context() context.Context { return r.ctx }

// Error keeps a failure.
func (r *recorder) Error(args ...any) { r.add(fmt.Sprint(args...)) }

// Errorf keeps a failure.
func (r *recorder) Errorf(format string, args ...any) { r.add(fmt.Sprintf(format, args...)) }

// Fatal keeps a failure and stops the check's goroutine.
func (r *recorder) Fatal(args ...any) {
	r.add(fmt.Sprint(args...))
	runtime.Goexit()
}

// Fatalf keeps a failure and stops the check's goroutine.
func (r *recorder) Fatalf(format string, args ...any) {
	r.add(fmt.Sprintf(format, args...))
	runtime.Goexit()
}

// add keeps msg.
func (r *recorder) add(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
}

// record runs check against h with a recorder on its own goroutine, so a
// Fatal stops only the check, and returns the failures it saw.
func record(t *testing.T, check func(t tb, h Harness), h Harness) []string {
	r := &recorder{ctx: t.Context()}
	var wg sync.WaitGroup
	wg.Go(func() { check(r, h) })
	wg.Wait()

	return r.msgs
}

// harness returns a harness over a mapStore that bad changes, on a fake
// clock.
func harness(bad func(s *mapStore) cache.Store) Harness {
	clk := NewClock()

	return Harness{Store: bad(newMapStore(clk)), Advance: clk.Add, Prefix: "t"}
}

// marked tracks the keys a Set wrote, for stores that treat them apart.
type marked struct {
	mu   sync.Mutex
	keys map[string]bool
}

// mark notes key as written by Set.
func (m *marked) mark(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.keys == nil {
		m.keys = map[string]bool{}
	}

	m.keys[key] = true
}

// has reports whether Set wrote key.
func (m *marked) has(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.keys[key]
}

// isCount reports whether v is plain decimal text.
func isCount(v []byte) bool {
	n, err := strconv.ParseInt(string(v), 10, 64)

	return err == nil && strconv.FormatInt(n, 10) == string(v)
}

// TestRun checks that the mapStore passes the whole suite, so each bad
// store below fails for its one change.
func TestRun(t *testing.T) {
	Run(t, map[string]func(t *testing.T) Harness{
		"map": func(t *testing.T) Harness {
			return harness(func(s *mapStore) cache.Store { return s })
		},
	})
}

// TestChecksFail runs each check against a store that gets that check
// wrong, and wants the recorder to see that failure and no other.
func TestChecksFail(t *testing.T) {
	cases := []struct {
		name  string
		check func(t tb, h Harness)
		bad   func(s *mapStore) cache.Store
		want  string
		// loose allows other failures too, for a check whose other cases
		// a slow goroutine can trip.
		loose bool
	}{
		{
			name:  "nil store",
			check: testSetGetDelete,
			bad:   func(*mapStore) cache.Store { return nil },
			want:  "cache: Store is nil",
		},
		{
			name:  "Get errors",
			check: testSetGetDelete,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, get: func(*mapStore, string) ([]byte, bool, error) { return nil, false, errBroken }}
			},
			want: "Get: broken",
		},
		{
			name:  "Set errors",
			check: testSetGetDelete,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, set: func(*mapStore, string, []byte, time.Duration) error { return errBroken }}
			},
			want: "Set: broken",
		},
		{
			name:  "Get always hits",
			check: testSetGetDelete,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, get: func(*mapStore, string) ([]byte, bool, error) { return []byte("x"), true, nil }}
			},
			want: "Get of a missing key found it",
		},
		{
			name:  "second Get is stale",
			check: testSetGetDelete,
			bad: func(s *mapStore) cache.Store {
				calls := 0

				return &badStore{mapStore: s, get: func(s *mapStore, key string) ([]byte, bool, error) {
					calls++
					if calls == 2 {
						return []byte("one"), true, nil
					}

					return s.Get(context.Background(), key)
				}}
			},
			want: `Get = "one", true, want`,
		},
		{
			name:  "empty value misses",
			check: testSetGetDelete,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, get: func(s *mapStore, key string) ([]byte, bool, error) {
					v, ok, err := s.Get(context.Background(), key)

					return v, ok && len(v) > 0, err
				}}
			},
			want: "Get of empty",
		},
		{
			name:  "Get shares its bytes",
			check: testSetGetDelete,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, get: func(s *mapStore, key string) ([]byte, bool, error) {
					s.mu.Lock()
					defer s.mu.Unlock()
					e, ok := s.live(key)

					return e.v, ok, nil
				}}
			},
			want: "store changed through a returned slice",
		},
		{
			name:  "Delete errors",
			check: testSetGetDelete,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, del: func(*mapStore, string) error { return errBroken }}
			},
			want: "Delete: broken",
		},
		{
			name:  "Delete does nothing",
			check: testSetGetDelete,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, del: func(*mapStore, string) error { return nil }}
			},
			want: "Get after Delete found it",
		},
		{
			name:  "short ttl doubled",
			check: testTTL,
			bad: ttlStore(func(ttl time.Duration) time.Duration {
				if ttl < 100*time.Millisecond {
					return 2 * ttl
				}

				return ttl
			}),
			want: "short is still there after its ttl",
		},
		{
			name:  "default ttl cut",
			check: testTTL,
			bad: ttlStore(func(ttl time.Duration) time.Duration {
				if ttl >= 100*time.Millisecond && ttl < time.Minute {
					return 60 * time.Millisecond
				}

				return ttl
			}),
			want: "default ended before the default TTL",
		},
		{
			name:  "default ttl stretched",
			check: testTTL,
			bad: ttlStore(func(ttl time.Duration) time.Duration {
				if ttl >= 100*time.Millisecond && ttl < time.Minute {
					return ttl + 100*time.Millisecond
				}

				return ttl
			}),
			want: "default is still there after the default TTL",
		},
		{
			name:  "long ttl cut",
			check: testTTL,
			bad: ttlStore(func(ttl time.Duration) time.Duration {
				if ttl >= time.Minute {
					return 100 * time.Millisecond
				}

				return ttl
			}),
			want: "long ended early",
		},
		{
			name:  "first Get errors",
			check: testRememberOnce,
			bad: func(s *mapStore) cache.Store {
				var once sync.Once

				return &badStore{mapStore: s, get: func(s *mapStore, key string) ([]byte, bool, error) {
					first := false
					once.Do(func() { first = true })
					if first {
						return nil, false, errBroken
					}

					return s.Get(context.Background(), key)
				}}
			},
			want: "runs = 1, bad = 1, want 1, 0",
		},
		{
			name:  "Set changes the value",
			check: testRememberOnce,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, set: func(s *mapStore, key string, v []byte, ttl time.Duration) error {
					return s.Set(context.Background(), key, bytes.ReplaceAll(v, []byte("computed"), []byte("computeX")), ttl)
				}}
			},
			want:  `stored = "computeX", true`,
			loose: true,
		},
		{
			name:  "Incr always one",
			check: testCountAtomic,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, incr: func(*mapStore, string, time.Duration) (int64, error) { return 1, nil }}
			},
			want: "count 1 handed out 2000 times",
		},
		{
			name:  "Incr errors",
			check: testCountAtomic,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, incr: func(*mapStore, string, time.Duration) (int64, error) { return 0, errBroken }}
			},
			want: "count 1 handed out 0 times (bad 2000)",
		},
		{
			name:  "window slides",
			check: testCountWindow,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, incr: func(s *mapStore, key string, window time.Duration) (int64, error) {
					n, err := s.Incr(context.Background(), key, window)
					s.mu.Lock()
					defer s.mu.Unlock()
					e := s.m[key]
					e.end = s.now().Add(window)
					s.m[key] = e

					return n, err
				}}
			},
			want: "Count = 3, <nil>, want 1",
		},
		{
			name:  "count reads back with a newline",
			check: testCountWindow,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, get: func(s *mapStore, key string) ([]byte, bool, error) {
					v, ok, err := s.Get(context.Background(), key)
					if ok && isCount(v) {
						v = append(v, '\n')
					}

					return v, ok, err
				}}
			},
			want: `Get of a count = "1\n", true, want 1`,
		},
		{
			name:  "number value starts again",
			check: testCountWindow,
			bad: setNumberStore(func(s *mapStore, key string, e entry, _ time.Duration) (int64, error) {
				s.m[key] = entry{v: []byte("1"), end: e.end}

				return 1, nil
			}),
			want: "Count of a number value = 1, <nil>, want 6",
		},
		{
			name:  "number value lives on",
			check: testCountWindow,
			bad: setNumberStore(func(s *mapStore, key string, e entry, window time.Duration) (int64, error) {
				n, _ := strconv.ParseInt(string(e.v), 10, 64)
				s.m[key] = entry{v: strconv.AppendInt(nil, n+1, 10), end: s.now().Add(window)}

				return n + 1, nil
			}),
			want: "a count from a value outlived the value's expiry",
		},
		{
			name:  "count parses loosely",
			check: testCountWindow,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, incr: func(s *mapStore, key string, window time.Duration) (int64, error) {
					s.mu.Lock()
					e, ok := s.live(key)
					if !ok {
						s.mu.Unlock()

						return s.Incr(context.Background(), key, window)
					}

					defer s.mu.Unlock()
					n, err := strconv.ParseInt(string(e.v), 10, 64)
					if err != nil {
						return 0, err
					}

					s.m[key] = entry{v: strconv.AppendInt(nil, n+1, 10), end: e.end}

					return n + 1, nil
				}}
			},
			want: "Count of the value",
		},
		{
			name:  "prefix dropped",
			check: testIsolation,
			bad: keyStore(func(key string) string {
				_, rest, _ := strings.Cut(key, ":")

				return rest
			}),
			want: `got "b/s", want "a/s"`,
		},
		{
			name:  "colon in a key folds spaces",
			check: testIsolation,
			bad: keyStore(func(key string) string {
				parts := strings.Split(key, ":")
				if len(parts) > 3 {
					parts = append(parts[:1], parts[2:]...)
				}

				return strings.Join(parts, ":")
			}),
			want: `space t changed: "colon"`,
		},
		{
			name:  "largest value cut",
			check: testLimits,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, set: func(s *mapStore, key string, v []byte, ttl time.Duration) error {
					if len(v) == cache.MaxValue {
						v = v[:len(v)-1]
					}

					return s.Set(context.Background(), key, v, ttl)
				}}
			},
			want: fmt.Sprintf("big read back as %d bytes", cache.MaxValue-1),
		},
		{
			name:  "count error quotes the key",
			check: testQuietErrors,
			bad: func(s *mapStore) cache.Store {
				return &badStore{mapStore: s, incr: func(s *mapStore, key string, window time.Duration) (int64, error) {
					n, err := s.Incr(context.Background(), key, window)
					if err != nil {
						return n, fmt.Errorf("count %q: %w", key, err)
					}

					return n, nil
				}}
			},
			want: "quotes the key or value",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Run the check against the bad store.
			got := record(t, tc.check, harness(tc.bad))
			if len(got) == 0 {
				t.Fatalf("no failure, want %q", tc.want)
			}

			// Each failure, or with loose at least one, is the one wanted.
			hits := 0
			for _, msg := range got {
				if strings.Contains(msg, tc.want) {
					hits++
				}
			}

			if hits == 0 || (!tc.loose && hits != len(got)) {
				t.Errorf("failures %q, want only %q", got, tc.want)
			}
		})
	}
}

// TestWantIs checks that wantIs passes a matching error and records any
// other.
func TestWantIs(t *testing.T) {
	// A wrapped target passes.
	got := record(t, func(t tb, _ Harness) {
		wantIs(t, fmt.Errorf("wrapped: %w", cache.ErrKey), cache.ErrKey, "key %q", "k")
	}, Harness{})
	if len(got) != 0 {
		t.Errorf("failures %q, want none", got)
	}

	// Another error, or none, fails and names the call.
	got = record(t, func(t tb, _ Harness) {
		wantIs(t, errBroken, cache.ErrTTL, "Set with a negative ttl")
		wantIs(t, nil, cache.ErrKey, "space %q", "s:t")
	}, Harness{})
	want := []string{
		fmt.Sprintf("Set with a negative ttl: error broken, want %v", cache.ErrTTL),
		fmt.Sprintf(`space "s:t": error <nil>, want %v`, cache.ErrKey),
	}

	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("failures %q, want %q", got, want)
	}
}

// TestUnreached checks that the fn unreached returns fails the test when
// it runs.
func TestUnreached(t *testing.T) {
	got := record(t, func(t tb, _ Harness) {
		if v, err := unreached(t)(t.Context()); v != "" || err != nil {
			t.Errorf("fn = %q, %v, want empty", v, err)
		}
	}, Harness{})

	if len(got) != 1 || got[0] != "Remember ran fn for a bad key" {
		t.Errorf("failures %q, want the one from fn", got)
	}
}

// ttlStore returns a store whose Set changes each ttl with change.
func ttlStore(change func(ttl time.Duration) time.Duration) func(s *mapStore) cache.Store {
	return func(s *mapStore) cache.Store {
		return &badStore{mapStore: s, set: func(s *mapStore, key string, v []byte, ttl time.Duration) error {
			return s.Set(context.Background(), key, v, change(ttl))
		}}
	}
}

// keyStore returns a store that changes each key with change before it
// reads or writes.
func keyStore(change func(key string) string) func(s *mapStore) cache.Store {
	return func(s *mapStore) cache.Store {
		return &badStore{
			mapStore: s,
			get: func(s *mapStore, key string) ([]byte, bool, error) {
				return s.Get(context.Background(), change(key))
			},
			set: func(s *mapStore, key string, v []byte, ttl time.Duration) error {
				return s.Set(context.Background(), change(key), v, ttl)
			},
		}
	}
}

// setNumberStore returns a store whose Incr on a number that Set wrote runs
// count, with the lock held, in place of the right one.
func setNumberStore(count func(s *mapStore, key string, e entry, window time.Duration) (int64, error)) func(s *mapStore) cache.Store {
	return func(s *mapStore) cache.Store {
		var set marked

		return &badStore{
			mapStore: s,
			set: func(s *mapStore, key string, v []byte, ttl time.Duration) error {
				set.mark(key)

				return s.Set(context.Background(), key, v, ttl)
			},
			incr: func(s *mapStore, key string, window time.Duration) (int64, error) {
				s.mu.Lock()
				e, ok := s.live(key)
				if !ok || !set.has(key) || !isCount(e.v) {
					s.mu.Unlock()

					return s.Incr(context.Background(), key, window)
				}

				defer s.mu.Unlock()

				return count(s, key, e, window)
			},
		}
	}
}
