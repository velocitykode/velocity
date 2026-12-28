package cache

import (
	"context"
	"strconv"
	"sync"
	"time"
)

// fakeStore is a Store in a map for the core's tests, with no bound.
type fakeStore struct {
	// mu guards items.
	mu sync.Mutex
	// items holds each key's value and expiry.
	items map[string]fakeItem
}

// fakeItem is one key's value and expiry.
type fakeItem struct {
	v   []byte
	exp time.Time
}

// newFake returns an empty fakeStore.
func newFake() *fakeStore { return &fakeStore{items: map[string]fakeItem{}} }

// live returns key's item if it has not expired.
func (f *fakeStore) live(key string) (fakeItem, bool) {
	it, ok := f.items[key]
	if ok && !time.Now().Before(it.exp) {
		delete(f.items, key)

		return fakeItem{}, false
	}

	return it, ok
}

// Get returns a copy of the value for key.
func (f *fakeStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	it, ok := f.live(key)
	if !ok {
		return nil, false, nil
	}

	return append([]byte{}, it.v...), true, nil
}

// Set keeps a copy of value until ttl passes.
func (f *fakeStore) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.items[key] = fakeItem{v: append([]byte{}, value...), exp: time.Now().Add(ttl)}

	return nil
}

// Delete removes key.
func (f *fakeStore) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.items, key)

	return nil
}

// Incr adds one to key, starting a window at the first.
func (f *fakeStore) Incr(_ context.Context, key string, window time.Duration) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	it, ok := f.live(key)
	if !ok {
		it = fakeItem{v: []byte("0"), exp: time.Now().Add(window)}
	}

	n, _ := strconv.ParseInt(string(it.v), 10, 64)
	it.v = strconv.AppendInt(nil, n+1, 10)
	f.items[key] = it

	return n + 1, nil
}
