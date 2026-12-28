// Package memory is the in-memory driver for storage, for tests and
// development. Importing this package registers the memory driver;
// Config.Driver memory selects it, which velocity.New sets from the app's
// StorageDriver field.
//
// Each Open makes a new, empty store; its files are gone when the process
// ends. Links are sealed tokens storage makes.
package memory

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"sync"
	"time"

	"go.vel.build/velocity/storage"
	"go.vel.build/velocity/storage/internal/ctxio"
)

func init() { storage.Register(driver{}) }

// driver opens an empty map as a store.
type driver struct{}

// Name returns memory.
func (driver) Name() string { return "memory" }

// Open returns a new, empty store.
func (driver) Open(context.Context, storage.Config) (storage.Store, error) {
	return &memory{id: rand.Text(), files: map[string]memFile{}}, nil
}

// memory keeps files in a map.
type memory struct {
	// id names this store in its sealed links.
	id string
	// mu guards files.
	mu sync.RWMutex
	// files are the stored files by key.
	files map[string]memFile
}

// Place names this store, so a sealed link opens only the store that made it.
func (m *memory) Place() string { return "memory:" + m.id }

// memFile is one stored file.
type memFile struct {
	// data is the bytes; never changed once stored.
	data []byte
	// info describes them.
	info storage.Info
}

// maxPut is the largest file Put stores, in bytes.
const maxPut = 64 << 20

// Put reads r whole, then stores it in one step. A file over 64 MiB is
// ErrTooLarge and stores nothing.
func (m *memory) Put(ctx context.Context, key string, r io.Reader, info storage.Info) error {
	// Read one byte past the most, to see a file that is longer.
	data, err := io.ReadAll(io.LimitReader(&ctxio.Reader{Ctx: ctx, R: r}, maxPut+1))
	if err == nil && len(data) > maxPut {
		err = fmt.Errorf("%w: over 64 MiB", storage.ErrTooLarge)
	}

	if err != nil {
		return fmt.Errorf("storage: memory: put %s: %w", key, err)
	}

	// Store it with its size and time.
	info.Key = key
	info.Size = int64(len(data))
	info.Modified = time.Now()

	m.mu.Lock()
	m.files[key] = memFile{data: data, info: info}
	m.mu.Unlock()

	return nil
}

// Open returns a reader over the stored bytes.
func (m *memory) Open(_ context.Context, key string) (io.ReadSeekCloser, storage.Info, error) {
	m.mu.RLock()
	f, ok := m.files[key]
	m.mu.RUnlock()
	if !ok {
		return nil, storage.Info{}, fmt.Errorf("%w: %s", storage.ErrNotFound, key)
	}

	return nopCloser{bytes.NewReader(f.data)}, f.info, nil
}

// Delete removes key.
func (m *memory) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.files, key)
	m.mu.Unlock()

	return nil
}

// URL returns storage.ErrNoLinks: memory links are sealed tokens Files makes.
func (*memory) URL(context.Context, string, time.Duration) (string, error) {
	return "", storage.ErrNoLinks
}

// nopCloser is a bytes.Reader with a Close that does nothing.
type nopCloser struct{ *bytes.Reader }

// Close does nothing.
func (nopCloser) Close() error { return nil }
