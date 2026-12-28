package file

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/internal/sessionhook"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/session"
)

// testID is a valid ID made from one repeated hex digit.
func testID(c byte) string { return strings.Repeat(string(c), 64) }

// openStore returns a file store in a new temporary folder.
func openStore(t testing.TB) (*fileStore, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "sessions")
	f, err := newFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { f.Close() })

	return f, dir
}

// writeRecord puts a record with the given header and data in dir.
func writeRecord(t *testing.T, dir, id string, expires time.Time, version uint64, data []byte) {
	t.Helper()
	b := binary.BigEndian.AppendUint64(nil, uint64(expires.Unix()))
	b = binary.BigEndian.AppendUint64(b, version)
	if err := os.WriteFile(filepath.Join(dir, id), append(b, data...), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFileStoreRoundTrip(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	f, dir := openStore(t)
	id := testID('a')

	// Save, then load before the expiry.
	if err := testkit.ErrOf(f.Save(t.Context(), id, []byte("data"), 0, c.T.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}

	b, err := dataOf(f.Load(t.Context(), id))
	if err != nil || string(b) != "data" {
		t.Fatalf("Load = %q, %v", b, err)
	}

	// The file is private to this user, and no temporary file is left.
	info, err := os.Stat(filepath.Join(dir, id))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("record mode = %v, %v; want 0600", info, err)
	}

	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("folder holds %d entries; want 1", len(entries))
	}

	// Save replaces.
	if err := testkit.ErrOf(f.Save(t.Context(), id, []byte("new"), 1, c.T.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}

	if b, _ := dataOf(f.Load(t.Context(), id)); string(b) != "new" {
		t.Errorf("Load after replace = %q", b)
	}

	// At the expiry it is gone.
	c.Add(time.Minute)
	if _, err := dataOf(f.Load(t.Context(), id)); err != session.ErrNotFound {
		t.Errorf("Load at expiry = %v; want session.ErrNotFound", err)
	}

	if _, err := os.Stat(filepath.Join(dir, id)); err == nil {
		t.Error("expired record still on disk")
	}

	if err := testkit.ErrOf(f.Save(t.Context(), id, []byte("again"), 0, c.T.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}

	// Delete removes it, and deleting again is fine.
	if err := f.Delete(t.Context(), id, 0); err != nil {
		t.Fatal(err)
	}

	if err := f.Delete(t.Context(), id, 0); err != nil {
		t.Errorf("second Delete = %v", err)
	}

	if _, err := dataOf(f.Load(t.Context(), id)); err != session.ErrNotFound {
		t.Errorf("Load after Delete = %v; want session.ErrNotFound", err)
	}
}

func TestFileStoreDirMode(t *testing.T) {
	_, dir := openStore(t)
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("folder mode = %v, %v; want 0700", info, err)
	}
}

func TestFileStoreRefusesBadID(t *testing.T) {
	f, dir := openStore(t)

	// A file a traversal would reach, which must stay untouched.
	outside := filepath.Join(filepath.Dir(dir), "outside")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"", "../outside", "..", ".", "/etc/passwd", testID('A'), testID('a') + "/x"} {
		if _, err := dataOf(f.Load(t.Context(), id)); err != errID {
			t.Errorf("Load(%q) = %v; want errID", id, err)
		}

		if err := testkit.ErrOf(f.Save(t.Context(), id, nil, 0, time.Now().Add(time.Hour))); err != errID {
			t.Errorf("Save(%q) = %v; want errID", id, err)
		}

		if err := f.Delete(t.Context(), id, 0); err != errID {
			t.Errorf("Delete(%q) = %v; want errID", id, err)
		}
	}

	if b, err := os.ReadFile(outside); err != nil || string(b) != "keep" {
		t.Errorf("outside file = %q, %v", b, err)
	}
}

func TestFileStoreShortRecord(t *testing.T) {
	f, dir := openStore(t)
	id := testID('b')
	if err := os.WriteFile(filepath.Join(dir, id), []byte("1234567"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := dataOf(f.Load(t.Context(), id)); err != session.ErrNotFound {
		t.Errorf("Load = %v; want session.ErrNotFound", err)
	}

	if _, err := os.Stat(filepath.Join(dir, id)); err == nil {
		t.Error("short record still on disk")
	}
}

func TestFileStoreSymlinkOut(t *testing.T) {
	f, dir := openStore(t)

	// A record that is a link out of the folder is refused by the root.
	outside := filepath.Join(filepath.Dir(dir), "secret")
	if err := os.WriteFile(outside, []byte("12345678secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	id := testID('c')
	if err := os.Symlink(outside, filepath.Join(dir, id)); err != nil {
		t.Fatal(err)
	}

	if b, err := dataOf(f.Load(t.Context(), id)); err == nil || err == session.ErrNotFound {
		t.Errorf("Load through a link out = %q, %v; want a root error", b, err)
	}
}

func TestFileStoreErrors(t *testing.T) {
	f, dir := openStore(t)
	id := testID('d')

	// A record that is a folder cannot be read, replaced or deleted.
	if err := os.MkdirAll(filepath.Join(dir, id, "child"), 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := dataOf(f.Load(t.Context(), id)); err == nil || errors.Is(err, session.ErrNotFound) {
		t.Errorf("Load of a folder = %v; want an error", err)
	}

	if err := testkit.ErrOf(f.Save(t.Context(), id, []byte("x"), 0, time.Now().Add(time.Hour))); err == nil {
		t.Error("Save over a folder = nil; want an error")
	}

	if err := f.Delete(t.Context(), id, 0); err == nil {
		t.Error("Delete of a full folder = nil; want an error")
	}

	// A failed rename leaves no temporary file.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tmpPrefix) {
			t.Errorf("left %s behind", e.Name())
		}
	}

	// A folder this user cannot write to fails the temporary file.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	if err := testkit.ErrOf(f.Save(t.Context(), testID('e'), []byte("x"), 0, time.Now().Add(time.Hour))); err == nil {
		t.Error("Save in a read-only folder = nil; want an error")
	}
}

func TestNewFileStoreErrors(t *testing.T) {
	// A folder under a file cannot be made.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := newFileStore(filepath.Join(file, "sessions")); err == nil {
		t.Error("newFileStore under a file = nil error")
	}

	// A folder this user cannot open cannot be the root.
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { os.Chmod(locked, 0o700) })

	if _, err := newFileStore(locked); err == nil {
		t.Error("newFileStore on a locked folder = nil error")
	}
}

func TestFileStoreSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := testkit.FakeClock(t, &now)
		f, dir := openStore(t)

		// Records: live, expired, short, unreadable; and temporary files, one
		// stale and one fresh, plus a file the store does not own.
		live, expired, short, locked := testID('1'), testID('2'), testID('3'), testID('4')
		if err := testkit.ErrOf(f.Save(t.Context(), live, nil, 0, c.T.Add(2*sweepEvery))); err != nil {
			t.Fatal(err)
		}

		if err := testkit.ErrOf(f.Save(t.Context(), expired, nil, 0, c.T.Add(time.Minute))); err != nil {
			t.Fatal(err)
		}

		if err := testkit.ErrOf(f.Save(t.Context(), locked, nil, 0, c.T.Add(time.Minute))); err != nil {
			t.Fatal(err)
		}

		write := func(name string, b []byte, mod time.Time) {
			t.Helper()
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, b, 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.Chtimes(p, mod, mod); err != nil {
				t.Fatal(err)
			}
		}

		write(short, []byte("123"), c.T)
		write(tmpPrefix+"stale", nil, c.T.Add(-sweepEvery))
		write(tmpPrefix+"fresh", nil, c.T.Add(sweepEvery))
		write("README", nil, c.T.Add(-2*sweepEvery))
		if err := os.Chmod(filepath.Join(dir, locked), 0); err != nil {
			t.Fatal(err)
		}

		// Before sweepEvery passes, a save sweeps nothing.
		c.Add(sweepEvery - time.Second)
		if err := testkit.ErrOf(f.Save(t.Context(), testID('5'), nil, 0, c.T.Add(2*sweepEvery))); err != nil {
			t.Fatal(err)
		}

		if _, err := os.Stat(filepath.Join(dir, expired)); err != nil {
			t.Errorf("swept too early: %v", err)
		}

		// Once it passes, the next save wakes the sweeper, which sweeps off the
		// request.
		c.Add(time.Second)
		if err := testkit.ErrOf(f.Save(t.Context(), testID('6'), nil, 0, c.T.Add(2*sweepEvery))); err != nil {
			t.Fatal(err)
		}

		synctest.Wait()

		for name, want := range map[string]bool{
			live: true, expired: false, short: false, locked: true,
			tmpPrefix + "stale": false, tmpPrefix + "fresh": true, "README": true,
			testID('5'): true, testID('6'): true,
		} {
			_, err := os.Lstat(filepath.Join(dir, name))
			if got := err == nil; got != want {
				t.Errorf("%s exists = %v; want %v", name, got, want)
			}
		}

		// A sweep counts the records left: live, locked, 5 and 6. The one
		// above ran beside the save of 6, so sweep again to be sure of it.
		f.sweep()
		if n := f.count.Load(); n != 4 {
			t.Errorf("count = %d, want 4", n)
		}
	})
}

func TestFileStoreSweepUnlistable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := testkit.FakeClock(t, &now)
		f, dir := openStore(t)
		expired := testID('7')
		if err := testkit.ErrOf(f.Save(t.Context(), expired, nil, 0, c.T)); err != nil {
			t.Fatal(err)
		}

		// A folder that cannot be listed skips the sweep but still saves.
		if err := os.Chmod(dir, 0o300); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { os.Chmod(dir, 0o700) })

		c.Add(sweepEvery)
		if err := testkit.ErrOf(f.Save(t.Context(), testID('8'), nil, 0, c.T.Add(time.Hour))); err != nil {
			t.Fatal(err)
		}

		synctest.Wait()

		os.Chmod(dir, 0o700)
		if _, err := os.Stat(filepath.Join(dir, expired)); err != nil {
			t.Errorf("expired record gone without a listing: %v", err)
		}
	})
}

func TestFileStoreErrorsHoldNoIDOrPath(t *testing.T) {
	f, dir := openStore(t)
	id := testID('9')

	// A folder in place of the record fails load, rename and delete.
	if err := os.MkdirAll(filepath.Join(dir, id, "child"), 0o700); err != nil {
		t.Fatal(err)
	}

	var errs []error
	_, err := dataOf(f.Load(t.Context(), id))
	errs = append(errs, err, testkit.ErrOf(f.Save(t.Context(), id, []byte("x"), 0, time.Now().Add(time.Hour))), f.Delete(t.Context(), id, 0))

	// A read-only folder fails the write.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}

	errs = append(errs, testkit.ErrOf(f.Save(t.Context(), testID('8'), []byte("x"), 0, time.Now().Add(time.Hour))))
	os.Chmod(dir, 0o700)

	// A link out of the folder fails the load inside the root.
	link := testID('7')
	if err := os.Symlink(filepath.Join(filepath.Dir(dir), "x"), filepath.Join(dir, link)); err != nil {
		t.Fatal(err)
	}

	_, err = dataOf(f.Load(t.Context(), link))
	errs = append(errs, err)

	for i, err := range errs {
		if err == nil {
			t.Fatalf("error %d is nil", i)
		}

		msg := err.Error()
		if strings.Contains(msg, id) || strings.Contains(msg, testID('8')) || strings.Contains(msg, link) ||
			strings.Contains(msg, dir) || strings.Contains(msg, tmpPrefix) || !strings.HasPrefix(msg, "session: file store ") {
			t.Errorf("error %d = %q; want a fixed text without an ID or path", i, msg)
		}
	}

	// The system error stays in the chain.
	if !errors.Is(errs[3], fs.ErrPermission) {
		t.Errorf("write error %v does not wrap ErrPermission", errs[3])
	}
}

func TestFileStoreVersions(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	f, _ := openStore(t)
	id, exp := testID('a'), c.T.Add(time.Hour)
	ctx := t.Context()

	// Create is version 1; each save over the current version adds 1.
	v, err := f.Save(ctx, id, []byte("one"), 0, exp)
	if err != nil || v != 1 {
		t.Fatalf("create = %d, %v", v, err)
	}

	if v, err = f.Save(ctx, id, []byte("two"), 1, exp); err != nil || v != 2 {
		t.Fatalf("save over 1 = %d, %v", v, err)
	}

	if b, lv, err := f.Load(ctx, id); string(b) != "two" || lv != 2 || err != nil {
		t.Fatalf("Load = %q, %d, %v", b, lv, err)
	}

	// A stale version, a create over an existing record, and a version for
	// a missing record are conflicts that change nothing.
	for _, tc := range []struct {
		id      string
		version uint64
	}{{id, 1}, {id, 0}, {id, 3}, {testID('b'), 1}} {
		if v, err := f.Save(ctx, tc.id, []byte("x"), tc.version, exp); !errors.Is(err, session.ErrConflict) || v != 0 {
			t.Errorf("Save(%.4s, %d) = %d, %v; want session.ErrConflict", tc.id, tc.version, v, err)
		}
	}

	if b, lv, _ := f.Load(ctx, id); string(b) != "two" || lv != 2 {
		t.Errorf("after conflicts: %q, %d", b, lv)
	}

	if _, _, err := f.Load(ctx, testID('b')); err != session.ErrNotFound {
		t.Errorf("conflict created a record: %v", err)
	}

	// After Delete the loaded version is stale.
	if err := f.Delete(ctx, id, 0); err != nil {
		t.Fatal(err)
	}

	if _, err := f.Save(ctx, id, []byte("back"), 2, exp); !errors.Is(err, session.ErrConflict) {
		t.Errorf("save after delete = %v; want session.ErrConflict", err)
	}

	// An expired record counts as missing: its version is stale and a
	// create replaces it.
	if _, err := f.Save(ctx, id, []byte("short-lived"), 0, c.T.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	c.Add(time.Minute)
	if _, err := f.Save(ctx, id, []byte("x"), 1, exp); !errors.Is(err, session.ErrConflict) {
		t.Errorf("save over an expired record = %v; want session.ErrConflict", err)
	}

	if v, err := f.Save(ctx, id, []byte("new"), 0, c.T.Add(time.Hour)); err != nil || v != 1 {
		t.Errorf("create over an expired record = %d, %v", v, err)
	}
}

func TestFileStoreVersionOverflow(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	f, dir := openStore(t)
	id := testID('c')
	writeRecord(t, dir, id, c.T.Add(time.Hour), math.MaxUint64, []byte("data"))

	// The last version loads but cannot grow, so no save wraps to 0.
	_, v, err := f.Load(t.Context(), id)
	if err != nil || v != math.MaxUint64 {
		t.Fatalf("Load = %d, %v", v, err)
	}

	if _, err := f.Save(t.Context(), id, []byte("x"), v, c.T.Add(time.Hour)); !errors.Is(err, session.ErrConflict) {
		t.Errorf("save over the last version = %v; want session.ErrConflict", err)
	}

	if b, _, _ := f.Load(t.Context(), id); string(b) != "data" {
		t.Errorf("record changed: %q", b)
	}
}

func TestFileStoreCraftedHeaders(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	f, dir := openStore(t)

	// A header with any version loads as written; the data is the manager's
	// to check.
	writeRecord(t, dir, testID('d'), c.T.Add(time.Hour), 7, []byte("junk"))
	if b, v, err := f.Load(t.Context(), testID('d')); string(b) != "junk" || v != 7 || err != nil {
		t.Errorf("Load = %q, %d, %v", b, v, err)
	}

	// Too short for the header, or expired: missing, and deleted.
	for i, b := range [][]byte{nil, make([]byte, 8), make([]byte, recordHeader-1)} {
		id := testID(byte('0' + i))
		if err := os.WriteFile(filepath.Join(dir, id), b, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, _, err := f.Load(t.Context(), id); err != session.ErrNotFound {
			t.Errorf("%d-byte record: %v", len(b), err)
		}

		if _, err := os.Stat(filepath.Join(dir, id)); err == nil {
			t.Errorf("%d-byte record still on disk", len(b))
		}
	}

	writeRecord(t, dir, testID('e'), c.T, 3, []byte("old"))
	if _, _, err := f.Load(t.Context(), testID('e')); err != session.ErrNotFound {
		t.Errorf("expired record: %v", err)
	}

	// Version 0, which no save writes, is a bad record: missing, deleted,
	// and a create replaces it.
	writeRecord(t, dir, testID('7'), c.T.Add(time.Hour), 0, []byte("zero"))
	if _, _, err := f.Load(t.Context(), testID('7')); err != session.ErrNotFound {
		t.Errorf("version 0 record: %v", err)
	}

	writeRecord(t, dir, testID('7'), c.T.Add(time.Hour), 0, []byte("zero"))
	if v, err := f.Save(t.Context(), testID('7'), nil, 0, c.T.Add(time.Hour)); err != nil || v != 1 {
		t.Errorf("create over a version 0 record = %d, %v", v, err)
	}

	// A record whose expiry is before 1970 is expired too.
	writeRecord(t, dir, testID('f'), time.Unix(-1, 0), 3, nil)
	if _, _, err := f.Load(t.Context(), testID('f')); err != session.ErrNotFound {
		t.Errorf("negative expiry: %v", err)
	}
}

func TestFileStoreCheckError(t *testing.T) {
	f, dir := openStore(t)
	id := testID('9')
	if _, err := f.Save(t.Context(), id, []byte("x"), 0, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	// A record this user cannot open fails the check, without its ID.
	if err := os.Chmod(filepath.Join(dir, id), 0); err != nil {
		t.Fatal(err)
	}

	_, err := f.Save(t.Context(), id, []byte("y"), 1, time.Now().Add(time.Hour))
	if err == nil || errors.Is(err, session.ErrConflict) || strings.Contains(err.Error(), id) || !strings.HasPrefix(err.Error(), "session: file store check:") {
		t.Errorf("Save = %v; want a check error without the ID", err)
	}
}

func TestFileStoreRemoveStaleKeepsReplaced(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	f, dir := openStore(t)
	id := testID('a')
	writeRecord(t, dir, id, c.T, 1, nil)

	// A save replaced the expired record before the delete ran: it stays.
	if _, err := f.Save(t.Context(), id, []byte("fresh"), 0, c.T.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	f.removeStale(id)
	if b, v, err := f.Load(t.Context(), id); string(b) != "fresh" || v != 1 || err != nil {
		t.Errorf("Load = %q, %d, %v", b, v, err)
	}
}

func TestFileStoreConcurrentSaveDelete(t *testing.T) {
	f, _ := openStore(t)
	id, exp := testID('b'), time.Now().Add(time.Hour)
	ctx := t.Context()
	if _, err := f.Save(ctx, id, []byte("0"), 0, exp); err != nil {
		t.Fatal(err)
	}

	// Many goroutines load and save over what they loaded, some delete,
	// some create. A save that wins always moves the version up by one;
	// every other outcome is session.ErrConflict.
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() {
			switch i % 10 {
			case 0:
				if err := f.Delete(ctx, id, 0); err != nil {
					t.Error(err)
				}

				return
			case 1:
				if v, err := f.Save(ctx, id, []byte("created"), 0, exp); err == nil && v != 1 || err != nil && !errors.Is(err, session.ErrConflict) {
					t.Errorf("create = %d, %v", v, err)
				}

				return
			}

			_, base, err := f.Load(ctx, id)
			if err != nil {
				return
			}

			if v, err := f.Save(ctx, id, []byte("x"), base, exp); err == nil && v != base+1 || err != nil && !errors.Is(err, session.ErrConflict) {
				t.Errorf("save over %d = %d, %v", base, v, err)
			}
		})
	}

	wg.Wait()
}

func TestFileStoreConcurrentSameVersion(t *testing.T) {
	f, _ := openStore(t)
	id, exp := testID('c'), time.Now().Add(time.Hour)
	if _, err := f.Save(t.Context(), id, nil, 0, exp); err != nil {
		t.Fatal(err)
	}

	// Every goroutine saves over version 1 at once: exactly one wins.
	var mu sync.Mutex
	wins := 0
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			_, err := f.Save(t.Context(), id, []byte("x"), 1, exp)
			if err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			} else if !errors.Is(err, session.ErrConflict) {
				t.Error(err)
			}
		})
	}

	wg.Wait()
	if wins != 1 {
		t.Errorf("%d saves over version 1 won; want 1", wins)
	}
}

func TestFileStoreConditionalDelete(t *testing.T) {
	f, dir := openStore(t)
	id, exp, ctx := testID('d'), time.Now().Add(time.Hour), t.Context()
	if _, err := f.Save(ctx, id, nil, 0, exp); err != nil {
		t.Fatal(err)
	}

	// Another version, or a version for a missing record, is a conflict
	// that deletes nothing.
	for _, tc := range []struct {
		id      string
		version uint64
	}{{id, 2}, {testID('e'), 1}} {
		if err := f.Delete(ctx, tc.id, tc.version); !errors.Is(err, session.ErrConflict) {
			t.Errorf("Delete(%.4s, %d) = %v; want session.ErrConflict", tc.id, tc.version, err)
		}
	}

	if _, _, err := f.Load(ctx, id); err != nil {
		t.Fatalf("record gone after conflicts: %v", err)
	}

	// The current version deletes; version 0 deletes anything, even nothing.
	if err := f.Delete(ctx, id, 1); err != nil {
		t.Fatal(err)
	}

	if err := f.Delete(ctx, id, 0); err != nil {
		t.Errorf("Delete of a missing record with 0 = %v", err)
	}

	// A record this user cannot open fails the check, without its ID.
	if _, err := f.Save(ctx, id, nil, 0, exp); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(filepath.Join(dir, id), 0); err != nil {
		t.Fatal(err)
	}

	err := f.Delete(ctx, id, 1)
	if err == nil || errors.Is(err, session.ErrConflict) || strings.Contains(err.Error(), id) {
		t.Errorf("Delete of an unreadable record = %v", err)
	}
}

func TestFileStoreLocksSpread(t *testing.T) {
	f, _ := openStore(t)

	// Random IDs land on every one of the locks.
	used := map[*sync.Mutex]bool{}
	for range 4096 {
		used[f.lock(randomID())] = true
	}

	if len(used) != lockCount {
		t.Errorf("IDs used %d of %d locks", len(used), lockCount)
	}
}

// dataOf returns the data and error of a Store's Load.
func dataOf(b []byte, _ uint64, err error) ([]byte, error) { return b, err }

// randomID returns a fresh session ID.
func randomID() string {
	var b [32]byte
	rand.Read(b[:])

	return hex.EncodeToString(b[:])
}

// fakeUsers makes a record of the bytes "user" a signed-in one for the
// test, in place of session's own check.
func fakeUsers(t *testing.T) {
	old := sessionhook.HasUser
	sessionhook.HasUser = func(b []byte) bool { return string(b) == "user" }
	t.Cleanup(func() { sessionhook.HasUser = old })
}

// TestFileStoreFull checks a store at maxFiles: a new anonymous record
// evicts the oldest anonymous one, a signed-in record saves even with none
// to evict, and an anonymous one with none to evict fails.
func TestFileStoreFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fakeUsers(t)
		c := testkit.FakeClock(t, &now)
		f, dir := openStore(t)
		save := func(id byte, data string) error {
			_, err := f.Save(t.Context(), testID(id), []byte(data), 0, c.T.Add(time.Hour))
			return err
		}

		// Two anonymous records, a then b, and a signed-in one.
		for _, r := range []struct {
			id   byte
			data string
		}{{'a', "guest"}, {'b', "guest"}, {'f', "user"}} {
			if err := save(r.id, r.data); err != nil {
				t.Fatal(err)
			}
		}

		exists := func(id byte) bool {
			_, err := os.Stat(filepath.Join(dir, testID(id)))
			return err == nil
		}

		// Full: a new guest evicts a, the oldest guest.
		f.count.Store(maxFiles)
		if err := save('c', "guest"); err != nil || exists('a') || !exists('b') || !exists('f') || f.count.Load() != maxFiles {
			t.Errorf("guest in a full store = %v, a %v b %v f %v, count %d", err, exists('a'), exists('b'), exists('f'), f.count.Load())
		}

		// A login evicts b, then c; with no guest left, the next login is
		// saved past the cap.
		for _, id := range []byte("12") {
			if err := save(id, "user"); err != nil {
				t.Errorf("login %c = %v", id, err)
			}
		}

		f.count.Store(maxFiles)
		if err := save('3', "user"); err != nil || f.count.Load() != maxFiles+1 {
			t.Errorf("login past the cap = %v, count %d", err, f.count.Load())
		}

		// A guest with no guest to evict fails, and asks for a sweep.
		if err := save('4', "guest"); err == nil || err.Error() != "session: file store full: 100000 records" {
			t.Errorf("guest with none to evict = %v", err)
		}

		// A minute on, the next refusal wakes the sweeper, which counts the
		// records there are; then a new guest saves.
		c.Add(fullEvery)
		save('4', "guest")
		synctest.Wait()
		if n := f.count.Load(); n != 4 {
			t.Fatalf("count after the sweep = %d, want 4", n)
		}

		if err := save('4', "guest"); err != nil {
			t.Errorf("guest after the sweep = %v", err)
		}
	})
}

// TestFileStoreEvictKeepsSignedIn checks that an anonymous record that now
// holds a user, written past the index, is not evicted.
func TestFileStoreEvictKeepsSignedIn(t *testing.T) {
	fakeUsers(t)
	c := testkit.FakeClock(t, &now)
	f, dir := openStore(t)
	if _, err := f.Save(t.Context(), testID('a'), []byte("guest"), 0, c.T.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	// Another process signs it in; the index still lists it as a guest.
	writeRecord(t, dir, testID('a'), c.T.Add(time.Hour), 2, []byte("user"))
	f.count.Store(maxFiles)
	if _, err := f.Save(t.Context(), testID('b'), []byte("guest"), 0, c.T.Add(time.Hour)); err == nil {
		t.Error("a guest saved with no guest to evict")
	}

	if _, err := os.Stat(filepath.Join(dir, testID('a'))); err != nil {
		t.Errorf("signed-in record evicted: %v", err)
	}
}

// TestFileStoreIndexAtOpen checks that a store opened on a folder lists its
// live anonymous records oldest first, and none of the signed-in, expired
// or unreadable ones.
func TestFileStoreIndexAtOpen(t *testing.T) {
	fakeUsers(t)
	c := testkit.FakeClock(t, &now)
	dir := filepath.Join(t.TempDir(), "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Guests written newest first, a signed-in record and an unreadable
	// guest.
	for i, id := range []byte("abc") {
		writeRecord(t, dir, testID(id), c.T.Add(time.Hour), 1, []byte("guest"))
		mod := c.T.Add(-time.Duration(i) * time.Minute)
		os.Chtimes(filepath.Join(dir, testID(id)), mod, mod)
	}

	writeRecord(t, dir, testID('f'), c.T.Add(time.Hour), 1, []byte("user"))
	writeRecord(t, dir, "README", c.T.Add(time.Hour), 1, []byte("guest"))
	writeRecord(t, dir, testID('d'), c.T.Add(time.Hour), 1, []byte("guest"))
	if err := os.Chmod(filepath.Join(dir, testID('d')), 0); err != nil {
		t.Fatal(err)
	}

	// The index holds c, b, a.
	f, err := newFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer f.Close()
	var got []string
	for {
		id, ok := f.anon.oldest()
		if !ok {
			break
		}

		got = append(got, id[:1])
	}

	if strings.Join(got, "") != "cba" {
		t.Errorf("index = %v, want c b a", got)
	}
}

// TestFileStoreIndexUnlistable checks that a folder that cannot be listed
// at open leaves the index empty.
func TestFileStoreIndexUnlistable(t *testing.T) {
	f, dir := openStore(t)
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	f.index()
	if _, ok := f.anon.oldest(); ok {
		t.Error("index filled from an unlistable folder")
	}
}

// TestAnonIndexCompacts checks that saving one guest over and over keeps
// the queue short, and that a dropped guest is never the oldest.
func TestAnonIndexCompacts(t *testing.T) {
	a := anonIndex{ids: map[string]uint64{}}
	for range 10 * sweepBatch {
		a.put("a")
	}

	a.put("b")
	if len(a.queue) > 2+sweepBatch+1 {
		t.Errorf("queue = %d entries for 2 guests", len(a.queue))
	}

	a.drop("a")
	if id, ok := a.oldest(); id != "b" || !ok {
		t.Errorf("oldest = %q, %v", id, ok)
	}
}

// TestFileStoreCount checks that creates, deletes and expired loads move
// the count, and that a fresh store counts what its folder holds.
func TestFileStoreCount(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	f, dir := openStore(t)
	for _, b := range []byte("123") {
		if _, err := f.Save(t.Context(), testID(b), nil, 0, c.T.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}

	if n := f.count.Load(); n != 3 {
		t.Errorf("count after 3 creates = %d", n)
	}

	// Delete one, and one twice; an update does not count.
	f.Delete(t.Context(), testID('1'), 0)
	f.Delete(t.Context(), testID('1'), 0)
	f.Save(t.Context(), testID('2'), nil, 1, c.T.Add(time.Minute))
	if n := f.count.Load(); n != 2 {
		t.Errorf("count after a delete = %d", n)
	}

	// A store opened on the folder counts the records there.
	g, err := newFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer g.Close()
	if n := g.count.Load(); n != 2 {
		t.Errorf("count at open = %d", n)
	}

	// An expired record that Load deletes leaves the count.
	c.Add(time.Hour)
	if _, _, err := f.Load(t.Context(), testID('3')); !errors.Is(err, session.ErrNotFound) {
		t.Fatal(err)
	}

	if n := f.count.Load(); n != 1 {
		t.Errorf("count after an expired load = %d", n)
	}
}

// TestFileStoreSweepBatches checks that a sweep reads a folder of more than
// sweepBatch names to the end.
func TestFileStoreSweepBatches(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	dir := filepath.Join(t.TempDir(), "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Write sweepBatch+10 expired records, and one live one.
	for i := range sweepBatch + 10 {
		writeRecord(t, dir, fmt.Sprintf("%064x", i+1), c.T.Add(-time.Minute), 1, nil)
	}

	writeRecord(t, dir, testID('f'), c.T.Add(time.Hour), 1, nil)

	// Open sweeps them all and counts the live one.
	f, err := newFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer f.Close()
	names, _ := os.ReadDir(dir)
	if len(names) != 1 || f.count.Load() != 1 {
		t.Errorf("left %d files, count %d", len(names), f.count.Load())
	}
}

// TestFileStoreCloseTwice checks that a second Close returns at once.
func TestFileStoreCloseTwice(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	f, err := newFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Errorf("second Close = %v", err)
	}
}

// TestKickWhileQueued checks that a second ask while one waits is dropped,
// not blocked on.
func TestKickWhileQueued(t *testing.T) {
	c := testkit.FakeClock(t, &now)
	f, _ := openStore(t)
	f.Close()

	// With the sweeper gone, the first ask fills the slot and the second
	// finds it full.
	c.Add(sweepEvery)
	f.kick(sweepEvery)
	c.Add(sweepEvery)
	f.kick(sweepEvery)
	if len(f.wake) != 1 {
		t.Errorf("asks waiting = %d, want 1", len(f.wake))
	}
}

// TestFileStoreSweepSkipsWriting checks that a sweep leaves a temporary
// file a save is still writing, however old its time looks, and deletes it
// once the save is done with it.
func TestFileStoreSweepSkipsWriting(t *testing.T) {
	f, dir := openStore(t)
	name := tmpPrefix + "busy"
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	old := now().Add(-2 * sweepEvery)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}

	f.writing.Store(name, struct{}{})
	f.sweep()
	if _, err := os.Lstat(p); err != nil {
		t.Fatalf("swept a file being written: %v", err)
	}

	f.writing.Delete(name)
	f.sweep()
	if _, err := os.Lstat(p); err == nil {
		t.Fatal("left a stale file")
	}
}
