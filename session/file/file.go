// Package file is the file driver for session. Importing this package
// registers the file driver; Config.Driver file selects it, which
// velocity.New sets from the app's SessionDriver field.
//
// It keeps one file per session in Config.Dir, and the cookie holds the
// session ID. Save and Delete for one ID are atomic within one process, not
// across processes sharing a folder. It keeps about 100,000 records: past
// that, a new session evicts the oldest anonymous ones, a signed-in session
// is saved past the cap, and a new anonymous session with none to evict
// fails. Expired records are deleted off the request, at open and then
// hourly. Manager.Close stops that work and closes the folder.
package file

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/sessionhook"
	"go.vel.build/velocity/session"
)

func init() { session.Register(driver{}) }

// driver opens file stores, one folder per Open.
type driver struct{}

// Name returns file.
func (driver) Name() string { return "file" }

// Open returns the store in cfg.Dir, making the folder if needed.
func (driver) Open(cfg session.Config) (session.Store, error) {
	if cfg.Dir == "" {
		return nil, config.Invalid("session", "Dir", cfg.Dir, "must be set")
	}

	return newFileStore(cfg.Dir)
}

// sweepEvery is how often the file store deletes expired records.
const sweepEvery = time.Hour

// maxFiles caps the records one store keeps, so a flood of new sessions
// cannot fill the disk or its inodes.
const maxFiles = 100_000

// fullEvery is how often a full store sweeps at most, to free the records
// that expired.
const fullEvery = time.Minute

// sweepBatch is how many names a sweep reads from the folder at a time.
const sweepBatch = 1000

// tmpPrefix starts the name of a record being written.
const tmpPrefix = ".tmp-"

// now is the clock, a variable so tests can move it.
var now = time.Now

// recordHeader is the size of a record's header: the expiry and the version,
// each 8 bytes big-endian.
const recordHeader = 16

// lockCount is how many locks the file store spreads its IDs over.
const lockCount = 64

// fileStore keeps one file per session in a folder: the record header, then
// the data. Save and Delete for one ID hold the same lock, so the version
// check and the write are one step within this process.
type fileStore struct {
	// root confines every file operation to the folder.
	root *os.Root
	// locks guard the records, picked by an ID's first byte.
	locks [lockCount]sync.Mutex
	// swept is when a sweep was last asked for, in Unix nanoseconds.
	swept atomic.Int64
	// writing holds the temporary files saves are writing now, which a
	// sweep leaves whatever their time, so a clock that jumps cannot make
	// it delete one before its rename.
	writing sync.Map
	// count is about how many records the folder holds: set by each sweep,
	// moved by the creates and deletes since.
	count atomic.Int64
	// wake asks the sweeper to run; stop ends it, and done is closed once it
	// has ended.
	wake, stop, done chan struct{}
	// halt closes stop, once.
	halt func()
	// anon lists the anonymous records, oldest first, for eviction.
	anon anonIndex
}

// newFileStore opens dir as a store, making it if needed.
func newFileStore(dir string) (*fileStore, error) {
	// Make the folder, readable by this user only.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}

	// Confine the store to it.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}

	// Sweep once now to count the records, then start the sweeper.
	f := &fileStore{root: root, wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	f.halt = sync.OnceFunc(func() { close(f.stop) })
	f.anon.ids = map[string]uint64{}
	f.swept.Store(now().UnixNano())
	f.sweep()
	f.index()
	go f.sweeper()

	return f, nil
}

// errFull is the error for a new anonymous session when the store holds
// maxFiles records and none of them is anonymous.
var errFull = fmt.Errorf("session: file store full: %d records", maxFiles)

// errID is the error for a name that is not a session ID.
var errID = errors.New("session: bad id")

// lock returns the lock of a valid id. Its hex digits are random, so the
// first byte spreads the IDs evenly.
func (f *fileStore) lock(id string) *sync.Mutex {
	// Pick the lock by the ID's first byte.
	b, _ := strconv.ParseUint(id[:2], 16, 8)

	return &f.locks[b%lockCount]
}

// Load returns the data for id and its version, or session.ErrNotFound when it is
// missing or expired. An expired record is deleted.
func (f *fileStore) Load(_ context.Context, id string) ([]byte, uint64, error) {
	// Refuse an ID of the wrong shape before touching the disk.
	if !session.ValidID(id) {
		return nil, 0, errID
	}

	// Read the record; a rename puts each one in place whole.
	b, err := f.root.ReadFile(id)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, session.ErrNotFound
	}

	if err != nil {
		return nil, 0, storeErr("load", err)
	}

	// Delete a short or expired record, unless a save replaced it since, and
	// report it missing.
	version := live(b)
	if version == 0 {
		f.removeStale(id)
		return nil, 0, session.ErrNotFound
	}

	return b[recordHeader:], version, nil
}

// Save writes data for id until expires if its version is still version,
// and returns the new version. Version 0 creates a record that must not
// exist yet.
func (f *fileStore) Save(_ context.Context, id string, data []byte, version uint64, expires time.Time) (uint64, error) {
	// Refuse an ID of the wrong shape before touching the disk.
	if !session.ValidID(id) {
		return 0, errID
	}

	// Delete expired records now and then, off the request. A full store
	// asks sooner and evicts the oldest anonymous records to make room; a
	// signed-in record is saved even past the cap.
	f.kick(sweepEvery)
	user := sessionhook.HasUser(data)
	if version == 0 && !f.room() && !user {
		f.kick(fullEvery)
		return 0, errFull
	}

	// Hold the ID's lock from the check to the rename.
	mu := f.lock(id)
	mu.Lock()
	defer mu.Unlock()

	// Check the stored version: none for a create, else the one loaded and
	// not expired. The last version cannot grow.
	cur, err := f.current(id)
	switch {
	case err != nil:
		return 0, err
	case cur != version, version == math.MaxUint64:
		return 0, session.ErrConflict
	}

	// Write the record to a temporary file with a random name.
	tmp := tmpPrefix + rand.Text()
	f.writing.Store(tmp, struct{}{})
	defer f.writing.Delete(tmp)

	b := binary.BigEndian.AppendUint64(make([]byte, 0, recordHeader+len(data)), uint64(expires.Unix()))
	b = binary.BigEndian.AppendUint64(b, version+1)
	if err := f.root.WriteFile(tmp, append(b, data...), 0o600); err != nil {
		f.root.Remove(tmp)
		return 0, storeErr("write", err)
	}

	// Move it into place in one step, and count a new record.
	if err := f.root.Rename(tmp, id); err != nil {
		f.root.Remove(tmp)
		return 0, storeErr("rename", err)
	}

	// Count a new record, and keep the anonymous ones in eviction order.
	if version == 0 {
		f.count.Add(1)
	}

	if user {
		f.anon.drop(id)
	} else {
		f.anon.put(id)
	}

	return version + 1, nil
}

// current returns the version of id's live record, or 0 when there is none.
// A short, version 0 or expired record counts as missing.
func (f *fileStore) current(id string) (uint64, error) {
	// Open the record; a missing one is no error.
	file, err := f.root.Open(id)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}

	if err != nil {
		return 0, storeErr("check", err)
	}

	defer file.Close()

	// Read its header.
	var h [recordHeader]byte
	n, _ := io.ReadFull(file, h[:])

	return live(h[:n]), nil
}

// Delete removes the record for id if its version is still version, or
// whatever is there for version 0.
func (f *fileStore) Delete(_ context.Context, id string, version uint64) error {
	// Refuse an ID of the wrong shape before touching the disk.
	if !session.ValidID(id) {
		return errID
	}

	// Hold the ID's lock from the check to the removal.
	mu := f.lock(id)
	mu.Lock()
	defer mu.Unlock()

	// Check the version, unless any will do.
	if version != 0 {
		cur, err := f.current(id)
		if err != nil {
			return err
		}

		if cur != version {
			return session.ErrConflict
		}
	}

	// Remove the file, and count it gone.
	err := f.root.Remove(id)
	switch {
	case err == nil:
		f.count.Add(-1)
		f.anon.drop(id)
	case !errors.Is(err, fs.ErrNotExist):
		return storeErr("delete", err)
	}

	return nil
}

// Close stops the sweeper, waits for it, then closes the folder.
func (f *fileStore) Close() error {
	f.halt()
	<-f.done

	return f.root.Close()
}

// removeStale deletes id's record if it is short or expired, checked under
// the ID's lock, so a record a save just replaced stays. A record it cannot
// open stays too. It reports whether the record is gone.
func (f *fileStore) removeStale(id string) bool {
	// Hold the ID's lock, then remove a dead record.
	mu := f.lock(id)
	mu.Lock()
	defer mu.Unlock()

	if cur, err := f.current(id); err == nil && cur == 0 && f.root.Remove(id) == nil {
		f.count.Add(-1)
		f.anon.drop(id)
		return true
	}

	return false
}

// room evicts the oldest anonymous records while the store is full, and
// reports whether it is under the cap after.
func (f *fileStore) room() bool {
	for f.count.Load() >= maxFiles {
		id, ok := f.anon.oldest()
		if !ok {
			return false
		}

		f.evict(id)
	}

	return true
}

// evict deletes id's record under its lock, unless it now belongs to a
// signed-in user.
func (f *fileStore) evict(id string) {
	// Hold the ID's lock, read the record, and keep a signed-in one.
	mu := f.lock(id)
	mu.Lock()
	defer mu.Unlock()

	b, err := f.root.ReadFile(id)
	if err != nil || len(b) >= recordHeader && sessionhook.HasUser(b[recordHeader:]) {
		return
	}

	if f.root.Remove(id) == nil {
		f.count.Add(-1)
	}
}

// index fills the anonymous index from the folder, oldest first by the
// time each record was written. Records it cannot read are left out.
func (f *fileStore) index() {
	// List the folder.
	dir, err := f.root.Open(".")
	if err != nil {
		return
	}

	defer dir.Close()

	// Collect each live anonymous record with its write time.
	type entry struct {
		id  string
		mod time.Time
	}

	var list []entry
	for {
		names, err := dir.Readdirnames(sweepBatch)
		for _, name := range names {
			if !session.ValidID(name) {
				continue
			}

			b, rerr := f.root.ReadFile(name)
			info, serr := f.root.Lstat(name)
			if rerr == nil && serr == nil && live(b) != 0 && !sessionhook.HasUser(b[recordHeader:]) {
				list = append(list, entry{name, info.ModTime()})
			}
		}

		if err != nil {
			break
		}
	}

	// Put them in the index, oldest first.
	slices.SortFunc(list, func(a, b entry) int { return a.mod.Compare(b.mod) })
	for _, e := range list {
		f.anon.put(e.id)
	}
}

// anonIndex lists anonymous records in the order they were last saved. A
// record saved again moves to the back; the stale queue entry it leaves is
// skipped, and dropped when the queue is compacted.
type anonIndex struct {
	// mu guards the fields below.
	mu sync.Mutex
	// seq numbers the saves; ids holds each record's last one.
	seq uint64
	ids map[string]uint64
	// queue is the saves, oldest first, stale ones included.
	queue []anonEntry
}

// anonEntry is one save of an anonymous record.
type anonEntry struct {
	id  string
	seq uint64
}

// put records a save of the anonymous record id.
func (a *anonIndex) put(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	// Number the save, then compact the queue once stale entries outnumber
	// live ones.
	a.seq++
	a.ids[id] = a.seq
	a.queue = append(a.queue, anonEntry{id, a.seq})
	if len(a.queue) > 2*len(a.ids)+sweepBatch {
		a.queue = slices.DeleteFunc(a.queue, func(e anonEntry) bool { return a.ids[e.id] != e.seq })
	}
}

// drop forgets id, deleted or now signed in.
func (a *anonIndex) drop(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	delete(a.ids, id)
}

// oldest takes the oldest anonymous record out of the index, and false
// when there is none.
func (a *anonIndex) oldest() (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	for len(a.queue) > 0 {
		e := a.queue[0]
		a.queue = a.queue[1:]
		if a.ids[e.id] == e.seq {
			delete(a.ids, e.id)
			return e.id, true
		}
	}

	return "", false
}

// storeErr returns err for op with a fixed text and only the system error
// inside, so neither a session ID nor a path reaches a log line.
func storeErr(op string, err error) error {
	// Keep the system error only, then add the fixed text.
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		err = pe.Err
	} else if le, ok := errors.AsType[*os.LinkError](err); ok {
		err = le.Err
	}

	return fmt.Errorf("session: file store %s: %w", op, err)
}

// kick asks the sweeper to run when the last ask is every or more ago.
func (f *fileStore) kick(every time.Duration) {
	// Ask at most once per every.
	t := now()
	last := f.swept.Load()
	if t.Sub(time.Unix(0, last)) < every || !f.swept.CompareAndSwap(last, t.UnixNano()) {
		return
	}

	// Wake the sweeper, unless an ask already waits.
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// sweeper sweeps each time it is woken, until Close.
func (f *fileStore) sweeper() {
	defer close(f.done)
	for {
		select {
		case <-f.wake:
			f.sweep()
		case <-f.stop:
			return
		}
	}
}

// sweep deletes expired records and stale temporary files, reading the
// folder sweepBatch names at a time, and counts the records left.
func (f *fileStore) sweep() {
	// List the folder.
	t := now()
	dir, err := f.root.Open(".")
	if err != nil {
		return
	}

	defer dir.Close()

	// Delete each expired record and each temporary file older than
	// sweepEvery, batch by batch. Errors are skipped: a record left behind
	// is tried again at the next sweep, and Load never returns an expired
	// one.
	var left int64
	for {
		names, err := dir.Readdirnames(sweepBatch)
		for _, name := range names {
			switch {
			case session.ValidID(name):
				if !f.removeStale(name) {
					left++
				}
			case strings.HasPrefix(name, tmpPrefix):
				if _, busy := f.writing.Load(name); busy {
					continue
				}

				if info, err := f.root.Lstat(name); err == nil && t.Sub(info.ModTime()) >= sweepEvery {
					f.root.Remove(name)
				}
			}
		}

		if err != nil {
			break
		}
	}

	// Count what is left.
	f.count.Store(left)
}

// live returns the version at the start of a record, or 0 when the record is
// too short or expired. No save writes version 0.
func live(b []byte) uint64 {
	// Check the length, then the expiry.
	if len(b) < recordHeader || !now().Before(time.Unix(int64(binary.BigEndian.Uint64(b)), 0)) {
		return 0
	}

	return binary.BigEndian.Uint64(b[8:])
}
