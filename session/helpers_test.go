package session

import (
	"bytes"
	"context"
	"maps"
	"math"
	"net/http/cookiejar"
	"slices"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/log"
)

// first returns the first of two values.
func first[A, B any](a A, _ B) A { return a }

func init() {
	for _, d := range []Driver{cookieDriver{}, fileDriver{}, failDriver{}, closeDriver{}} {
		Register(d)
	}
}

// cookieDriver is a driver named test-cookie that opens no store, as the
// cookie driver does.
type cookieDriver struct{}

// Name returns test-cookie.
func (cookieDriver) Name() string { return "test-cookie" }

// Open returns no store.
func (cookieDriver) Open(Config) (Store, error) { return nil, nil }

// fileDriver is a driver named test-file that keeps each Dir in a memStore that
// honours expiry, as the file driver keeps a folder.
type fileDriver struct{}

// folders are the stores fileDriver opened, by Dir.
var folders sync.Map

// Name returns test-file.
func (fileDriver) Name() string { return "test-file" }

// Open returns the store of cfg.Dir, the same one for the same Dir.
func (fileDriver) Open(cfg Config) (Store, error) {
	if cfg.Dir == "" {
		return nil, config.Invalid("session", "Dir", cfg.Dir, "must be set")
	}

	s, _ := folders.LoadOrStore(cfg.Dir, &memStore{m: map[string][]byte{}, v: map[string]uint64{}, exp: map[string]time.Time{}, expiry: true})

	return s.(*memStore), nil
}

// folder returns the store fileDriver keeps for dir.
func folder(t testing.TB, dir string) *memStore {
	t.Helper()
	s, ok := folders.Load(dir)
	if !ok {
		t.Fatalf("no store for %s", dir)
	}

	return s.(*memStore)
}

// records returns the IDs of the records in dir's store.
func records(t testing.TB, dir string) []string {
	t.Helper()
	s := folder(t, dir)
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Sorted(maps.Keys(s.m))
}

// writeRecord puts a record with the given expiry, version and data in
// dir's store.
func writeRecord(t testing.TB, dir, id string, expires time.Time, version uint64, data []byte) {
	t.Helper()
	s := folder(t, dir)
	s.mu.Lock()
	defer s.mu.Unlock()

	s.m[id], s.v[id], s.exp[id] = data, version, expires
}

// sessionRecords returns the names of the records in dir that hold a
// session, leaving out markers.
func sessionRecords(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	for _, id := range records(t, dir) {
		if _, ok := markerAt(t, dir, id); !ok {
			names = append(names, id)
		}
	}

	return names
}

// markerAt returns the target of the marker record id in dir, and whether
// the record is a marker.
func markerAt(t *testing.T, dir, id string) (string, bool) {
	t.Helper()
	s := folder(t, dir)
	s.mu.Lock()
	defer s.mu.Unlock()

	return isMarker(s.m[id])
}

// logBuffer returns a logger that writes to the returned buffer.
func logBuffer(t *testing.T) (*log.Logger, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	l, err := log.NewWriter(log.DefaultConfig(), &buf)
	if err != nil {
		t.Fatal(err)
	}

	return l, &buf
}

// newJar returns an empty cookie jar.
func newJar() (*cookiejar.Jar, error) { return cookiejar.New(nil) }

// memStore is a Store in memory, with versions, whose methods can be made
// to fail.
type memStore struct {
	mu sync.Mutex
	m  map[string][]byte
	// v holds each record's version.
	v map[string]uint64
	// exp holds each record's expiry, which counts only when expiry is set:
	// an expired record is missing, as in the file driver.
	exp    map[string]time.Time
	expiry bool
	// loadErr, saveErr and deleteErr fail the method when set; markerErr
	// fails a Save of a marker only.
	loadErr, saveErr, deleteErr, markerErr error
	// beforeDelete, when set, runs once before the next Delete.
	beforeDelete func(id string)
	// beforeSave, when set, runs once before the next Save.
	beforeSave func(id string, data []byte)
	// lastExpires is the expiry of the last Save.
	lastExpires time.Time
}

// newMemStore returns an empty memStore.
func newMemStore() *memStore {
	return &memStore{m: map[string][]byte{}, v: map[string]uint64{}, exp: map[string]time.Time{}}
}

// cur returns the version of id's live record, or 0 when there is none.
func (s *memStore) cur(id string) uint64 {
	if s.expiry && !now().Before(s.exp[id]) {
		return 0
	}

	return s.v[id]
}

// Load returns the data for id and its version.
func (s *memStore) Load(_ context.Context, id string) ([]byte, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.loadErr != nil {
		return nil, 0, s.loadErr
	}

	b, ok := s.m[id]
	if !ok || s.expiry && s.cur(id) == 0 {
		delete(s.m, id)
		delete(s.v, id)

		return nil, 0, ErrNotFound
	}

	return b, s.v[id], nil
}

// Save keeps data for id if its version is still version.
func (s *memStore) Save(_ context.Context, id string, data []byte, version uint64, expires time.Time) (uint64, error) {
	// Run the hook once, outside the lock, as a racing request would.
	if hook := s.beforeSave; hook != nil {
		s.beforeSave = nil
		hook(id, data)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.saveErr != nil {
		return 0, s.saveErr
	}

	if _, ok := isMarker(data); ok && s.markerErr != nil {
		return 0, s.markerErr
	}

	if s.cur(id) != version || s.expiry && version == math.MaxUint64 {
		return 0, ErrConflict
	}

	s.m[id] = data
	s.v[id] = version + 1
	s.exp[id] = expires
	s.lastExpires = expires

	return version + 1, nil
}

// Delete removes id if its version is still version, or any for 0.
func (s *memStore) Delete(_ context.Context, id string, version uint64) error {
	// Run the hook once, outside the lock, as a racing request would.
	if hook := s.beforeDelete; hook != nil {
		s.beforeDelete = nil
		hook(id)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.deleteErr != nil {
		return s.deleteErr
	}

	if version != 0 && s.cur(id) != version {
		return ErrConflict
	}

	delete(s.m, id)
	delete(s.v, id)

	return nil
}

// managers returns a cookie and a file driver manager by name.
func managers(t *testing.T) map[string]*Manager {
	return map[string]*Manager{"cookie": cookieManager(t), "file": first(fileManager(t))}
}

// login returns the cookie value of a session holding user=7.
func login(t *testing.T, m *Manager) string {
	t.Helper()

	return cookieValue(t, send(newRouter(t, m, kv), "PUT", "/put?k=user&v=7", ""))
}
