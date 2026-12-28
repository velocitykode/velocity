// Package memory is the memory driver for cache. Importing this package
// registers the memory driver; Config.Driver memory selects it, which
// velocity.New sets from the app's CacheDriver field.
//
// It keeps values in the process within Config.MaxBytes and evicts the least
// recently used. MaxBytes must be at least 4256, room for one entry and one
// count of the shortest key, p:s:k; with a longer prefix, space or key, such
// as the default prefix cache, a Count at that size fails. Counts get an eighth of MaxBytes, one space
// at most a quarter of that, and values never evict them; a new count in a
// full budget or share fails with cache.ErrCountsFull, and live counts go on.
package memory

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity/cache"
	"go.vel.build/velocity/config"
)

func init() { cache.Register(driver{}) }

// driver opens memory stores; each Open makes a new, empty store.
type driver struct{}

// Name returns memory.
func (driver) Name() string { return "memory" }

// Open returns an empty store bounded by cfg.MaxBytes. It fails when
// MaxBytes is under minBytes, too small for one entry and one count of the
// shortest key.
func (driver) Open(_ context.Context, cfg cache.Config) (cache.Store, error) {
	if cfg.MaxBytes < minBytes {
		return nil, config.Invalid("cache", "MaxBytes", cfg.MaxBytes, fmt.Sprintf("must be at least %d, room for one entry and one count", minBytes))
	}

	return newStore(cfg.MaxBytes), nil
}

// entryCost is the bytes an entry costs beyond its key and value: the map
// slot, the list element, the entry and allocation rounding. The live heap
// per entry, less key and value, measured up to 212 bytes on darwin/arm64
// (TestMemoryBoundAttack, tiny values).
const entryCost = 224

// The counts' budget, kept apart from the values' so writes of values never
// evict a live count.
const (
	// countShare is the share of MaxBytes the counts get: an eighth.
	countShare = 8
	// spaceShare is the share of the counts' budget one space may hold: a
	// quarter, so a flood in one space leaves the others counting.
	spaceShare = 4
	// countCost is the bytes a count costs beyond its key: the map slot,
	// the count and allocation rounding. The live heap measured 116 bytes
	// per count with its key on darwin/arm64 (TestCountBudgetAttack).
	countCost = 128
	// sweepEvery is how often a full count budget or space share looks for
	// expired counts. Each look walks every count under the lock, so one
	// full share plus short windows elsewhere can cost one walk a second.
	sweepEvery = time.Second
	// minKey is the shortest key a cache.Cache sends: prefix, space and
	// key of one byte each, as p:s:k.
	minKey = len("p:s:k")
	// minBytes is the least MaxBytes Open takes: one space's share of the
	// counts holds one count of the shortest key. The values' seven eighths
	// then hold an entry of that key too.
	minBytes = int64(countShare * spaceShare * (minKey + countCost))
)

// errOverMax is the error for an entry that alone costs more than the
// values' budget.
var errOverMax = fmt.Errorf("%w: the entry alone is over MaxBytes", cache.ErrTooLarge)

// errCount is the error for a Count on a key that holds a value that is not
// a whole number.
var errCount = errors.New("cache: the key holds a value that is not a count")

// errCountMax is the error for a Count on a count at its largest.
var errCountMax = errors.New("cache: the count is at its largest")

// store is the memory driver's store: values in a map plus a list from most
// to least recently used, and counts in a map of their own with their own
// budget. Many goroutines can use one at once.
type store struct {
	// mu guards everything below.
	mu sync.Mutex
	// max bounds used.
	max int64
	// used is the cost of every value entry.
	used int64
	// items finds a value entry's list element by key.
	items map[string]*list.Element
	// lru holds the value entries, most recently used first.
	lru *list.List
	// counts are the live windows by key, never evicted by values.
	counts map[string]*count
	// countMax bounds countUsed.
	countMax int64
	// countUsed is the cost of every count.
	countUsed int64
	// spaceUsed is the cost of the counts in each space, by the key up to
	// its second colon.
	spaceUsed map[string]int64
	// swept is when a full budget or share last looked for expired counts.
	swept time.Time
	// soonest is no later than the earliest expiry among the counts, so a
	// sweep before it would find nothing.
	soonest time.Time
	// now is the clock; tests replace it.
	now func() time.Time
}

// count is one window's count.
type count struct {
	n       int64
	expires time.Time
}

// entry is one key and its value.
type entry struct {
	key     string
	value   []byte
	expires time.Time
}

// newStore returns an empty store bounded by max bytes: an eighth for
// counts, the rest for values.
func newStore(max int64) *store {
	countMax := max / countShare

	return &store{
		max:       max - countMax,
		items:     map[string]*list.Element{},
		lru:       list.New(),
		counts:    map[string]*count{},
		countMax:  countMax,
		spaceUsed: map[string]int64{},
		now:       time.Now,
	}
}

// cost returns what an entry for key and value costs.
func cost(key string, value []byte) int64 { return int64(len(key)+len(value)) + entryCost }

// Get returns a copy of the value for key and whether it was there.
func (m *store) Get(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// A count reads as decimal text, as redis has it.
	if c := m.liveCount(key); c != nil {
		return strconv.AppendInt(nil, c.n, 10), true, nil
	}

	e := m.live(key)
	if e == nil {
		return nil, false, nil
	}

	// Append to an empty slice, so a hit is never nil.
	return append([]byte{}, e.Value.(*entry).value...), true, nil
}

// Set writes a copy of value for key until ttl passes. It fails with
// cache.ErrTooLarge if the entry alone, its full key (prefix:space:key) and
// value plus 224 bytes, costs more than the values' seven eighths of MaxBytes.
func (m *store) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	if cost(key, value) > m.max {
		return errOverMax
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// The value replaces a count, as redis's SET does.
	m.dropCount(key)
	m.put(key, bytes.Clone(value), m.now().Add(ttl))

	return nil
}

// Delete removes key.
func (m *store) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if e, ok := m.items[key]; ok {
		m.remove(e)
	}

	m.dropCount(key)

	return nil
}

// Incr adds one to the count at key; a missing or expired count starts at
// one and ends after window. A value that is a whole number becomes a count
// that keeps the value's expiry, as redis's INCR has it. When the counts'
// budget or the key's space share is full, it drops the expired counts, at
// most once per sweepEvery and only once one may have expired, and fails if
// still full.
func (m *store) Incr(_ context.Context, key string, window time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Add one to a live count, keeping the window's end.
	if c := m.liveCount(key); c != nil {
		if c.n == math.MaxInt64 {
			return 0, errCountMax
		}

		c.n++

		return c.n, nil
	}

	// Start from a value that is a whole number; any other value is not a
	// count.
	now := m.now()
	start, expires := int64(0), now.Add(window)
	e := m.live(key)
	if e != nil {
		en := e.Value.(*entry)
		n, ok := wholeNumber(string(en.value))
		if !ok {
			return 0, errCount
		}

		start, expires = n, en.expires
	}

	if start == math.MaxInt64 {
		return 0, errCountMax
	}

	// Make room for the count within the budget and its space's share, or
	// fail closed.
	need, sp := countNeed(key)
	full := func() bool {
		return m.countUsed+need > m.countMax || m.spaceUsed[sp]+need > m.countMax/spaceShare
	}

	if full() && now.Sub(m.swept) >= sweepEvery && !now.Before(m.soonest) {
		m.sweep(now)
	}

	if full() {
		return 0, cache.ErrCountsFull
	}

	// Move the key into the counts.
	if e != nil {
		m.remove(e)
	}

	m.counts[key] = &count{n: start + 1, expires: expires}
	m.countUsed += need
	m.spaceUsed[sp] += need
	if len(m.counts) == 1 || expires.Before(m.soonest) {
		m.soonest = expires
	}

	return start + 1, nil
}

// wholeNumber parses s as redis reads a count: decimal, with no plus sign,
// no leading zero and no -0.
func wholeNumber(s string) (int64, bool) {
	if s == "" || s[0] == '+' || len(s) > 1 && s[0] == '0' || strings.HasPrefix(s, "-0") {
		return 0, false
	}

	n, err := strconv.ParseInt(s, 10, 64)

	return n, err == nil
}

// sweep drops every count expired at now, and notes the earliest expiry
// left.
func (m *store) sweep(now time.Time) {
	m.swept, m.soonest = now, time.Time{}
	for k, c := range m.counts {
		switch {
		case !now.Before(c.expires):
			m.dropCount(k)
		case m.soonest.IsZero() || c.expires.Before(m.soonest):
			m.soonest = c.expires
		}
	}
}

// liveCount returns the count for key, or nil if it is missing or expired.
// It drops an expired count.
func (m *store) liveCount(key string) *count {
	c, ok := m.counts[key]
	if !ok {
		return nil
	}

	if !m.now().Before(c.expires) {
		m.dropCount(key)

		return nil
	}

	return c
}

// dropCount removes the count for key, if there is one.
func (m *store) dropCount(key string) {
	if _, ok := m.counts[key]; !ok {
		return
	}

	// Free its cost in the budget and in its space.
	delete(m.counts, key)
	need, sp := countNeed(key)
	m.countUsed -= need
	m.spaceUsed[sp] -= need
	if m.spaceUsed[sp] == 0 {
		delete(m.spaceUsed, sp)
	}
}

// countNeed returns what a count at key costs, and its space.
func countNeed(key string) (int64, string) { return int64(len(key)) + countCost, spaceOf(key) }

// spaceOf returns the space of a full key, Prefix:name:key, as the text up to
// its second colon, or "" for a key without two colons.
func spaceOf(key string) string {
	_, rest, ok := strings.Cut(key, ":")
	if !ok {
		return ""
	}

	name, _, ok := strings.Cut(rest, ":")
	if !ok {
		return ""
	}

	return key[:len(key)-len(rest)+len(name)]
}

// live returns the element for key, or nil if it is missing or expired. It
// removes an expired entry and marks a live one as just used.
func (m *store) live(key string) *list.Element {
	e, ok := m.items[key]
	if !ok {
		return nil
	}

	if !m.now().Before(e.Value.(*entry).expires) {
		m.remove(e)

		return nil
	}

	m.lru.MoveToFront(e)

	return e
}

// put stores value for key until expires as the most recently used entry,
// then evicts the least recently used until the cost fits the bound.
func (m *store) put(key string, value []byte, expires time.Time) {
	if e, ok := m.items[key]; ok {
		m.remove(e)
	}

	m.items[key] = m.lru.PushFront(&entry{key: key, value: value, expires: expires})
	m.used += cost(key, value)
	for m.used > m.max {
		m.remove(m.lru.Back())
	}
}

// remove drops the entry of element e.
func (m *store) remove(e *list.Element) {
	en := m.lru.Remove(e).(*entry)
	delete(m.items, en.key)
	m.used -= cost(en.key, en.value)
}
