// Package memory is the ratelimit Store for one process. Importing this
// package registers the memory driver; StoreConfig.Driver memory selects
// it, which velocity.New sets from the app's RateLimitDriver field.
// New makes a Store directly:
//
//	store, err := memory.New(100_000)
//	lim, err := ratelimit.New(cfg, store)
package memory

import (
	"context"
	"hash/maphash"
	"maps"
	"sync"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/ratelimit"
)

func init() { ratelimit.Register(driver{}) }

// driver opens memory stores; each Open makes a new, empty store.
type driver struct{}

// Name returns memory.
func (driver) Name() string { return "memory" }

// Open returns an empty store that holds at most cfg.Size keys.
func (driver) Open(_ context.Context, cfg ratelimit.StoreConfig) (ratelimit.Store, error) {
	s, err := New(cfg.Size)
	if err != nil {
		return nil, err
	}

	return s, nil
}

// shards is the most locks a Store splits its keys across.
const shards = 64

// perShard is the fewest keys a shard holds, so that a small store is one
// shard and fills only when it holds max keys.
const perShard = 1024

// sample is how many entries a full shard looks at to pick one to drop.
const sample = 8

// Store is a ratelimit.Store in this process's memory that holds at most the
// keys New was given; make one with New. Many goroutines can use one at
// once. TATs count nanoseconds since 1970, as ratelimit.Store says, so a
// change of the wall clock moves them too. A new key in a full shard drops
// the entry with the earliest TAT among 8 it samples at random: an expired
// one, else the one nearest a full burst. A dropped key that is still held
// back starts again with a fresh burst; size a Store well above the keys a
// server sees in one Burst x Per/Rate.
type Store struct {
	// seed keys the hash of each key.
	seed maphash.Seed
	// shards hold the entries; a key's hash picks its shard.
	shards []shard
}

// epoch is the time TATs count from: 1970, as ratelimit.Store says.
var epoch = time.Unix(0, 0)

// shard is one lock and the entries under it.
type shard struct {
	// mu guards tats.
	mu sync.Mutex
	// tats maps a key's hash to its TAT in nanoseconds since 1970.
	tats map[uint64]int64
	// max is how many entries tats may hold.
	max int
	// drops counts the entries dropped since tats was last rebuilt.
	drops int
}

// New returns a Store that holds at most size keys. It fails if size is
// less than 1.
func New(size int) (*Store, error) {
	// Refuse a store that can hold nothing.
	if size < 1 {
		return nil, config.Invalid("ratelimit", "Size", size, "must be at least 1")
	}

	// Split size across the shards, so their sum is size exactly.
	n := min(shards, max(1, size/perShard))
	m := &Store{seed: maphash.MakeSeed(), shards: make([]shard, n)}
	for i := range n {
		m.shards[i].max = size / n
		if i < size%n {
			m.shards[i].max++
		}

		m.shards[i].tats = make(map[uint64]int64)
	}

	return m, nil
}

// Take counts one request of key at now under l, as ratelimit.Store says.
func (m *Store) Take(_ context.Context, key string, now time.Time, l ratelimit.Limit) (time.Duration, error) {
	// Find the key's shard.
	h := maphash.String(m.seed, key)
	s := &m.shards[h%uint64(len(m.shards))]
	t := int64(now.Sub(epoch))

	// Run the step under the shard's lock, so it is atomic per key.
	s.mu.Lock()
	defer s.mu.Unlock()

	tat, ok := s.tats[h]
	if !ok {
		tat = t
	}

	tat, wait, err := l.Step(tat, t)
	if err != nil {
		return 0, err
	}

	if wait != 0 {
		return time.Duration(wait), nil
	}

	// Make room for a new key, then keep the new TAT.
	if !ok && len(s.tats) >= s.max {
		s.drop()
	}

	s.tats[h] = tat

	return 0, nil
}

// drop deletes the entry with the earliest TAT among the first sample the
// map yields. Go starts each range over a map at a random entry. After max
// drops it copies the entries to a new map, since a Go map that keeps
// deleting and inserting can grow past what it holds.
func (s *shard) drop() {
	var (
		victim uint64
		least  int64
		n      int
	)

	for h, tat := range s.tats {
		if n == 0 || tat < least {
			victim, least = h, tat
		}

		if n++; n == sample {
			break
		}
	}

	delete(s.tats, victim)

	// Rebuild the map once its drops add up to its size.
	if s.drops++; s.drops == s.max {
		tats := make(map[uint64]int64, s.max)
		maps.Copy(tats, s.tats)
		s.tats, s.drops = tats, 0
	}
}
