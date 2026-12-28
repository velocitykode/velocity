package local

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/storage"
)

// pngBytes is the head of a PNG file.
var pngBytes = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 64)...)

// newFiles returns storage on the local driver in a temp folder.
func newFiles(t testing.TB) *storage.Files {
	t.Helper()
	cfg := storage.DefaultConfig()
	cfg.Driver = "local"
	cfg.Dir = filepath.Join(t.TempDir(), "files")
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	return f
}

// TestDriver checks the driver's name, the Dir it needs and the place it
// names.
func TestDriver(t *testing.T) {
	if got := (driver{}).Name(); got != "local" {
		t.Errorf("Name = %q, want local", got)
	}

	// No Dir is a setting error, through New too.
	cfg := storage.DefaultConfig()
	cfg.Driver = "local"
	cfg.Dir = ""
	if _, err := storage.New(t.Context(), cfg, nil); err == nil || err.Error() != `storage: Dir="" must be set` {
		t.Errorf("New without Dir = %v", err)
	}

	// The place is the absolute folder.
	cfg.Dir = "rel/files"
	s, err := (driver{}).Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	abs, _ := filepath.Abs(cfg.Dir)
	if got := s.(interface{ Place() string }).Place(); got != "local:"+abs {
		t.Errorf("Place = %q, want local:%s", got, abs)
	}

	// The driver makes no links of its own.
	if _, err := s.URL(t.Context(), "a", 1); !errors.Is(err, storage.ErrNoLinks) {
		t.Errorf("URL = %v, want ErrNoLinks", err)
	}
}

// TestRoundTrip checks Put, Open and Delete on disk.
func TestRoundTrip(t *testing.T) {
	f := newFiles(t)
	ctx := t.Context()
	if _, err := f.Put(ctx, "a/b", bytes.NewReader(pngBytes)); err != nil {
		t.Fatal(err)
	}

	rc, info, err := f.Open(ctx, "a/b")
	if err != nil {
		t.Fatal(err)
	}

	data, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(data, pngBytes) || info.Type != "image/png" || info.Size != int64(len(pngBytes)) {
		t.Errorf("Open = %d bytes, %+v", len(data), info)
	}

	// An empty file sniffs as text.
	if _, err := f.Put(ctx, "empty", strings.NewReader("")); err != nil {
		t.Fatal(err)
	}

	if _, info, err := f.Open(ctx, "empty"); err != nil || info.Size != 0 {
		t.Errorf("Open(empty) = %+v, %v", info, err)
	}

	// Delete removes it, and again is not an error.
	for range 2 {
		if err := f.Delete(ctx, "a/b"); err != nil {
			t.Fatal(err)
		}
	}

	if _, _, err := f.Open(ctx, "a/b"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Open after Delete = %v, want ErrNotFound", err)
	}
}

// TestClose checks that Close closes the folder, again too, and that the
// next call opens it again.
func TestClose(t *testing.T) {
	f := newFiles(t)
	if err := f.Close(); err != nil {
		t.Fatalf("Close before use = %v", err)
	}

	if _, err := f.Put(t.Context(), "a", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}

	if _, err := f.Put(t.Context(), "b", strings.NewReader("y")); err != nil {
		t.Errorf("Put after Close = %v", err)
	}
}

// errReader yields data, then fails with err.
type errReader struct {
	// data comes first.
	data []byte
	// err comes after.
	err error
}

// Read returns data, then err.
func (r *errReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}

	n := copy(p, r.data)
	r.data = r.data[n:]

	return n, nil
}

// TestPartialWrite checks that a failed write leaves no temporary file and
// keeps the old file whole.
func TestPartialWrite(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Driver = "local"
	cfg.Dir = t.TempDir()
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	boom := errors.New("boom")
	if _, err := f.Put(ctx, "a/old", bytes.NewReader(pngBytes)); err != nil {
		t.Fatal(err)
	}

	// A failed replace and a failed new key leave the old file alone.
	for _, key := range []string{"a/old", "a/new"} {
		src := &errReader{data: bytes.Repeat([]byte("y"), 100<<10), err: boom}
		if _, err := f.Put(ctx, key, src); !errors.Is(err, boom) {
			t.Errorf("Put(%s) = %v, want boom", key, err)
		}
	}

	// A cancelled context stops the write.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.Put(cctx, "a/cancelled", bytes.NewReader(bytes.Repeat([]byte("z"), 4096))); !errors.Is(err, context.Canceled) {
		t.Errorf("Put with a cancelled context = %v", err)
	}

	// On disk only the old file is left: no temporary files.
	if got := listDir(t, cfg.Dir); !slices.Equal(got, []string{"a", "a/old"}) {
		t.Errorf("files on disk = %v", got)
	}
}

// listDir returns every path under dir, relative and slash-separated.
func listDir(t *testing.T, dir string) []string {
	t.Helper()
	var got []string
	err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if p != dir {
			rel, _ := filepath.Rel(dir, p)
			got = append(got, filepath.ToSlash(rel))
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return got
}

// TestLocalModes checks the file and folder modes on disk.
func TestLocalModes(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Driver = "local"
	cfg.Dir = filepath.Join(t.TempDir(), "new", "files")
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	// New touches no disk.
	if _, err := os.Stat(cfg.Dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("New made the folder: %v", err)
	}

	if _, err := f.Put(t.Context(), "a/b/c", bytes.NewReader(pngBytes)); err != nil {
		t.Fatal(err)
	}

	for p, want := range map[string]fs.FileMode{"": fs.ModeDir | 0o750, "a": fs.ModeDir | 0o750, "a/b": fs.ModeDir | 0o750, "a/b/c": 0o640} {
		st, err := os.Stat(filepath.Join(cfg.Dir, p))
		if err != nil {
			t.Fatal(err)
		}

		if st.Mode() != want {
			t.Errorf("mode of %q = %v, want %v", p, st.Mode(), want)
		}
	}
}

// TestLocalTraversal checks that symlinks out of the folder never let a key
// read or write outside it.
func TestLocalTraversal(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "files")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{dir, outside} {
		if err := os.Mkdir(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A folder link and a file link that point out of the root.
	if err := os.Symlink(outside, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "secret")); err != nil {
		t.Fatal(err)
	}

	cfg := storage.DefaultConfig()
	cfg.Driver = "local"
	cfg.Dir = dir
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	for _, key := range []string{"out/secret", "secret"} {
		if _, _, err := f.Open(ctx, key); err == nil || !strings.Contains(err.Error(), "path escapes") {
			t.Errorf("Open(%s) = %v, want an escape error", key, err)
		}

		w := httptest.NewRecorder()
		if err := f.Serve(w, httptest.NewRequest("GET", "/", nil), key); !errors.Is(err, storage.ErrNotFound) || w.Body.Len() != 0 {
			t.Errorf("Serve(%s) = %v, body %q", key, err, w.Body)
		}
	}

	if _, err := f.Put(ctx, "out/new", strings.NewReader("x")); err == nil {
		t.Error("Put through a link out of the root succeeded")
	}

	if err := f.Delete(ctx, "out/secret"); err == nil {
		t.Error("Delete through a link out of the root succeeded")
	}

	// The file outside is untouched and nothing new is there.
	if names, _ := os.ReadDir(outside); len(names) != 1 {
		t.Errorf("outside holds %d entries, want 1", len(names))
	}
}

// TestLocalErrors checks the disk faults the local driver reports.
func TestLocalErrors(t *testing.T) {
	ctx := t.Context()

	// A Dir that is a file cannot be made into a folder.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := storage.DefaultConfig()
	cfg.Driver = "local"
	cfg.Dir = file
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.Put(ctx, "a", strings.NewReader("x")); err == nil {
		t.Error("Put into a file Dir succeeded")
	}

	if _, _, err := f.Open(ctx, "a"); err == nil || errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Open in a file Dir = %v", err)
	}

	if err := f.Delete(ctx, "a"); err == nil {
		t.Error("Delete in a file Dir succeeded")
	}

	// A folder without permission cannot be opened.
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })

	cfg.Dir = locked
	if f, err = storage.New(t.Context(), cfg, nil); err != nil {
		t.Fatal(err)
	}

	if _, _, err := f.Open(ctx, "a"); err == nil {
		t.Error("Open in a locked Dir succeeded")
	}

	// In a working folder: a key under a file, a key that is a folder, a
	// read-only folder, and a folder that is not empty.
	f = newFiles(t)
	if _, err := f.Put(ctx, "a/b", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}

	if _, err := f.Put(ctx, "a/b/c", strings.NewReader("x")); err == nil {
		t.Error("Put under a file succeeded")
	}

	for _, key := range []string{"a", "a/b/c"} {
		if _, _, err := f.Open(ctx, key); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("Open(%s) = %v, want ErrNotFound", key, err)
		}
	}

	if _, err := f.Put(ctx, "a", strings.NewReader("x")); err == nil {
		t.Error("Put over a folder succeeded")
	}

	// A folder, or a path under a file, holds no file: Delete leaves it.
	for _, key := range []string{"a", "a/b/c"} {
		if err := f.Delete(ctx, key); err != nil {
			t.Errorf("Delete(%s) = %v, want nil", key, err)
		}
	}

	if _, _, err := f.Open(ctx, "a/b"); err != nil {
		t.Errorf("Delete of the folder removed its file: %v", err)
	}

	cfg.Dir = t.TempDir()
	ro, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ro.Put(ctx, "ro/x", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}

	roDir := filepath.Join(cfg.Dir, "ro")
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(roDir, 0o700) })

	if _, err := ro.Put(ctx, "ro/y", strings.NewReader("x")); err == nil {
		t.Error("Put into a read-only folder succeeded")
	}

	if err := ro.Delete(ctx, "ro/x"); err == nil {
		t.Error("Delete in a read-only folder succeeded")
	}
}

// TestLocalKeyClash checks that a key under another key's file, or a key
// that is a folder of other keys, is ErrKeyClash, a 409, on the local
// driver, and that nothing is changed.
func TestLocalKeyClash(t *testing.T) {
	f := newFiles(t)
	ctx := t.Context()
	for _, key := range []string{"a", "c/d"} {
		if _, err := f.Put(ctx, key, strings.NewReader(key)); err != nil {
			t.Fatal(err)
		}
	}

	for _, key := range []string{"a/b", "a/b/c", "c"} {
		_, err := f.Put(ctx, key, strings.NewReader("x"))
		if !errors.Is(err, storage.ErrKeyClash) || !errors.Is(err, problem.Conflict) {
			t.Errorf("Put(%s) = %v, want ErrKeyClash", key, err)
		}
	}

	for key, want := range map[string]string{"a": "a", "c/d": "c/d"} {
		rc, _, err := f.Open(ctx, key)
		if err != nil {
			t.Fatal(err)
		}

		data, _ := io.ReadAll(rc)
		rc.Close()
		if string(data) != want {
			t.Errorf("%s holds %q", key, data)
		}
	}
}

// cutReader reads r, then fails with an error that wraps io.EOF, as a
// reader cut midway can.
type cutReader struct{ r io.Reader }

// Read reads r and turns its end into a wrapped io.EOF.
func (c *cutReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err == io.EOF {
		return n, fmt.Errorf("upstream cut: %w", io.EOF)
	}

	return n, err
}

// TestPutWrappedEOF checks that a reader that fails with a wrapped io.EOF
// fails Put and leaves no file: only io.EOF itself is a clean end.
func TestPutWrappedEOF(t *testing.T) {
	f := newFiles(t)
	_, err := f.Put(t.Context(), "a/cut.txt", &cutReader{strings.NewReader("half a file")})
	if err == nil || !strings.Contains(err.Error(), "upstream cut") {
		t.Fatalf("Put = %v, want the reader's error", err)
	}

	if _, _, err := f.Open(t.Context(), "a/cut.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Open after a cut Put = %v, want ErrNotFound", err)
	}
}
