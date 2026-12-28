package storage_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/storage"
	_ "go.vel.build/velocity/storage/local"
	_ "go.vel.build/velocity/storage/memory"
)

// The file bodies the tests store.
var (
	// pngBytes is the head of a PNG file.
	pngBytes = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 64)...)
	// gifBytes is the head of a GIF file.
	gifBytes = []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	// pdfBytes is the head of a PDF file.
	pdfBytes = []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n")
	// svgBytes is an SVG image with a script.
	svgBytes = []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	// htmlBytes is a page with a script.
	htmlBytes = []byte("<!DOCTYPE html><html><script>alert(1)</script></html>")
)

// testKey is a valid app key for crypt.
const testKey = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="

// newKeys returns a keyring from key.
func newKeys(t testing.TB, key string) *crypt.Keyring {
	t.Helper()
	k, err := crypt.New(crypt.Config{Key: config.NewSecret(key)})
	if err != nil {
		t.Fatal(err)
	}

	return k
}

// newFiles returns storage on driver, local in a temp folder, with links.
func newFiles(t testing.TB, driver string, links storage.Signer) *storage.Files {
	t.Helper()
	cfg := storage.DefaultConfig()
	cfg.Driver = driver
	cfg.Dir = filepath.Join(t.TempDir(), "files")
	f, err := storage.New(t.Context(), cfg, links)
	if err != nil {
		t.Fatal(err)
	}

	return f
}

// drivers are the drivers every shared test runs on, by name.
var drivers = []string{"local", "memory"}

// init registers the test drivers.
func init() {
	storage.Register(failDriver{})
	storage.Register(fakeDriver{})
	storage.Register(storeDriver{name: "test-closer", store: opened})
	storage.Register(storeDriver{name: "test-nostore"})
}

// TestDefaultConfig checks the defaults the page names.
func TestDefaultConfig(t *testing.T) {
	cfg := storage.DefaultConfig()
	want := storage.Config{
		Dir:      "storage/files",
		MaxSize:  10485760,
		Types:    []string{"image/png", "image/jpeg", "image/gif", "image/webp"},
		LinkPath: "/files",
	}
	if fmt.Sprint(cfg) != fmt.Sprint(want) {
		t.Errorf("DefaultConfig() = %+v, want %+v", cfg, want)
	}
}

// TestCheckKey checks the key rules, with traversal, absolute paths,
// separators, NUL and unicode look-alikes.
func TestCheckKey(t *testing.T) {
	good := []string{"a", "avatars/x1", "invoices/2026-0042.pdf", "a/b/c_d.e-f", "a..b", "0", strings.Repeat("a", 512), strings.Repeat("ab/", 170) + "ab"}
	for _, k := range good {
		if err := storage.CheckKey(k); err != nil {
			t.Errorf("CheckKey(%q) = %v, want nil", k, err)
		}
	}

	bad := []string{
		"", strings.Repeat("a", 513),
		"..", "../x", "a/../b", "a/..", "./a", "a/./b", ".hidden", "a/.b", "...",
		"/etc/passwd", "/a", "a/", "a//b", "/",
		`a\b`, `..\x`, `c:\x`, "c:", "a:b",
		"a\x00b", "a\x00", "\x00",
		"A", "Avatars/x", "aB",
		"a b", "a\tb", "a\nb", "a%2e%2e", "a?b", "a#b", "a*b", "~a", "a+b",
		"é", "e\u0301", "\uff41", "a\u2215b", "a\u2044b", "a\u2024\u2024b", "\u2024\u2024/x", "a\uff0fb", "\ufeffa", "a\u200bb", "\xff", "a\xc0\xafb",
	}
	for _, k := range bad {
		if err := storage.CheckKey(k); !errors.Is(err, storage.ErrKey) || !errors.Is(err, problem.Invalid) {
			t.Errorf("CheckKey(%q) = %v, want ErrKey", k, err)
		}
	}
}

// TestNewErrors checks the configs New and NewStore refuse.
func TestNewErrors(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*storage.Config)
		want string
	}{
		{"zero cap", func(c *storage.Config) { c.MaxSize = 0 }, "storage: MaxSize=0 must be above zero"},
		{"zero cap and no link path", func(c *storage.Config) { c.MaxSize, c.LinkPath = 0, "" }, "storage: MaxSize=0 must be above zero\nstorage: LinkPath=\"\" is not a path such as /files"},
		{"negative cap", func(c *storage.Config) { c.MaxSize = -1 }, "storage: MaxSize=-1 must be above zero"},
		{"empty link path", func(c *storage.Config) { c.LinkPath = "" }, `storage: LinkPath="" is not a path such as /files`},
		{"relative link path", func(c *storage.Config) { c.LinkPath = "files" }, `storage: LinkPath="files" is not a path such as /files`},
		{"slash link path", func(c *storage.Config) { c.LinkPath = "/" }, `storage: LinkPath="/" is not a path such as /files`},
		{"trailing slash", func(c *storage.Config) { c.LinkPath = "/files/" }, `storage: LinkPath="/files/" is not a path such as /files`},
		{"wildcard", func(c *storage.Config) { c.LinkPath = "/f/{x}" }, `storage: LinkPath="/f/{x}" is not a path such as /files`},
		{"no dir", func(c *storage.Config) { c.Dir = "" }, `storage: Dir="" must be set`},
		{"empty driver", func(c *storage.Config) { c.Driver = "" }, `storage: driver "" must be set`},
		{"s3 not passed", func(c *storage.Config) { c.Driver = "s3" }, `storage: no driver s3: import _ "go.vel.build/velocity/storage/s3"`},
		{"failing driver", func(c *storage.Config) { c.Driver, c.Bucket = "test-fail", "b" }, "storage: driver test-fail: no bucket"},
		{"driver setting", func(c *storage.Config) { c.Driver = "test-fail" }, `storage: Bucket="" must be set`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := storage.DefaultConfig()
			cfg.Driver = "local"
			tt.edit(&cfg)
			_, err := storage.New(t.Context(), cfg, nil)
			if err == nil || err.Error() != tt.want {
				t.Errorf("New = %v\nwant %s", err, tt.want)
			}
		})
	}

	// The driver opens with New's context: a done one stops it.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg := storage.DefaultConfig()
	cfg.Driver, cfg.Bucket = "test-fail", "b"
	if _, err := storage.New(ctx, cfg, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("New with a done ctx = %v", err)
	}

	// NewStore checks the rules and needs a store.
	cfg = storage.DefaultConfig()
	if _, err := storage.NewStore(cfg, nil, nil); err == nil || err.Error() != "storage: Store is nil" {
		t.Errorf("NewStore(nil) = %v", err)
	}

	cfg.MaxSize = 0
	if _, err := storage.NewStore(cfg, &fakeStore{}, nil); err == nil {
		t.Error("NewStore with a zero cap succeeded")
	}
}

// TestClose checks that Close closes the local folder, again too, and that
// the next call opens it again.
func TestClose(t *testing.T) {
	for _, driver := range []string{"local", "memory"} {
		f := newFiles(t, driver, nil)
		if err := f.Close(); err != nil {
			t.Fatalf("%s: Close before use = %v", driver, err)
		}

		if _, err := f.Put(t.Context(), "a", strings.NewReader("x")); err != nil {
			t.Fatalf("%s: Put = %v", driver, err)
		}

		if err := f.Close(); err != nil {
			t.Fatalf("%s: Close = %v", driver, err)
		}

		if _, err := f.Put(t.Context(), "b", strings.NewReader("y")); err != nil {
			t.Errorf("%s: Put after Close = %v", driver, err)
		}
	}
}

// failDriver is a driver named test-fail whose Open fails.
type failDriver struct{}

// Name returns test-fail.
func (failDriver) Name() string { return "test-fail" }

// Open fails with ctx's error once it is done, a setting error without a
// bucket, else a plain error.
func (failDriver) Open(ctx context.Context, cfg storage.Config) (storage.Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if cfg.Bucket == "" {
		return nil, config.Invalid("storage", "Bucket", cfg.Bucket, "must be set")
	}

	return nil, errors.New("no bucket")
}

// fakeDriver is a driver named test-fake that opens a fakeStore.
type fakeDriver struct{}

// Name returns test-fake.
func (fakeDriver) Name() string { return "test-fake" }

// Open returns a fakeStore with links of its own.
func (fakeDriver) Open(context.Context, storage.Config) (storage.Store, error) {
	return &fakeStore{url: "https://cdn.example/x"}, nil
}

// TestNew checks that New picks the driver Config.Driver names, that
// Drivers lists the registered ones, and that a missing one names the package
// to import.
func TestNew(t *testing.T) {
	// The named driver gives the store's own links.
	cfg := storage.DefaultConfig()
	cfg.Driver = "test-fake"
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	if u, err := f.URL(t.Context(), "a", time.Minute); u != "https://cdn.example/x" || err != nil {
		t.Errorf("URL = %q, %v", u, err)
	}

	// The registry has the drivers the test binary registers.
	if got := testkit.Imported("storage"); !slices.Equal(got, []string{"local", "memory", "test-closer", "test-fail", "test-fake", "test-nostore"}) {
		t.Errorf("Drivers = %q", got)
	}

	// A name with no driver is ErrNoDriver.
	cfg.Driver = "test-missing"
	_, err = storage.New(t.Context(), cfg, nil)
	if !errors.Is(err, storage.ErrNoDriver) || err.Error() != "storage: no driver test-missing: "+testkit.NoDriver("storage") {
		t.Errorf("New without the driver = %v", err)
	}
}

// fakeStore is a Store whose calls fail or answer as set.
type fakeStore struct {
	// err is what every call returns, when set.
	err error
	// url is what URL returns.
	url string
	// info is what Open returns.
	info storage.Info
	// data is what Open reads.
	data []byte
	// readErr fails each read of the opened file, when set.
	readErr error
}

// Put drains r and returns err.
func (s *fakeStore) Put(_ context.Context, _ string, r io.Reader, _ storage.Info) error {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}

	return s.err
}

// Open returns data and info, or err.
func (s *fakeStore) Open(context.Context, string) (io.ReadSeekCloser, storage.Info, error) {
	if s.err != nil {
		return nil, storage.Info{}, s.err
	}

	if s.readErr != nil {
		return failingReader{s.readErr}, s.info, nil
	}

	return readSeekNopCloser{bytes.NewReader(s.data)}, s.info, nil
}

// failingReader fails every read with err.
type failingReader struct{ err error }

// Read fails.
func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// Seek finds a 10-byte file.
func (failingReader) Seek(off int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return 10 + off, nil
	}

	return off, nil
}

// Close does nothing.
func (failingReader) Close() error { return nil }

// Delete returns err.
func (s *fakeStore) Delete(context.Context, string) error { return s.err }

// URL returns url, or err, or ErrNoLinks when url is empty.
func (s *fakeStore) URL(context.Context, string, time.Duration) (string, error) {
	if s.err != nil {
		return "", s.err
	}

	if s.url == "" {
		return "", storage.ErrNoLinks
	}

	return s.url, nil
}

// readSeekNopCloser adds a Close to a bytes.Reader.
type readSeekNopCloser struct{ *bytes.Reader }

// Close does nothing.
func (readSeekNopCloser) Close() error { return nil }

// TestPutOpenDelete checks the round trip on each driver.
func TestPutOpenDelete(t *testing.T) {
	for _, driver := range drivers {
		t.Run(driver, func(t *testing.T) {
			f := newFiles(t, driver, nil)
			ctx := t.Context()

			// Put sniffs the type and counts the bytes.
			before := time.Now()
			info, err := f.Put(ctx, "invoices/2026-0042.pdf", bytes.NewReader(pdfBytes))
			if err != nil {
				t.Fatal(err)
			}

			if info.Key != "invoices/2026-0042.pdf" || info.Size != int64(len(pdfBytes)) || info.Type != "application/pdf" || info.Modified.Before(before) {
				t.Errorf("Put = %+v", info)
			}

			// Open reads the same bytes and Info.
			rc, got, err := f.Open(ctx, "invoices/2026-0042.pdf")
			if err != nil {
				t.Fatal(err)
			}

			data, _ := io.ReadAll(rc)
			rc.Close()
			if !bytes.Equal(data, pdfBytes) || got.Key != info.Key || got.Size != info.Size || got.Type != info.Type || got.Modified.IsZero() {
				t.Errorf("Open = %q, %+v", data, got)
			}

			// A second Put replaces the file.
			if _, err := f.Put(ctx, "invoices/2026-0042.pdf", bytes.NewReader(pngBytes)); err != nil {
				t.Fatal(err)
			}

			if _, got, _ := f.Open(ctx, "invoices/2026-0042.pdf"); got.Type != "image/png" || got.Size != int64(len(pngBytes)) {
				t.Errorf("after replace Open = %+v", got)
			}

			// An empty file is fine.
			if info, err := f.Put(ctx, "empty", strings.NewReader("")); err != nil || info.Size != 0 || info.Type != "text/plain; charset=utf-8" {
				t.Errorf("Put empty = %+v, %v", info, err)
			}

			// Delete removes it, and again is not an error.
			for range 2 {
				if err := f.Delete(ctx, "invoices/2026-0042.pdf"); err != nil {
					t.Fatal(err)
				}
			}

			if _, _, err := f.Open(ctx, "invoices/2026-0042.pdf"); !errors.Is(err, storage.ErrNotFound) || !errors.Is(err, problem.NotFound) {
				t.Errorf("Open after Delete = %v, want ErrNotFound", err)
			}

			// A missing key is not found.
			if _, _, err := f.Open(ctx, "nope"); !errors.Is(err, storage.ErrNotFound) {
				t.Errorf("Open(nope) = %v", err)
			}

			// A bad key never reaches the store.
			for _, call := range []func() error{
				func() error { _, err := f.Put(ctx, "../x", strings.NewReader("x")); return err },
				func() error { _, _, err := f.Open(ctx, "../x"); return err },
				func() error { return f.Delete(ctx, "../x") },
				func() error { _, err := f.URL(ctx, "../x", time.Minute); return err },
				func() error {
					return f.Serve(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), "../x")
				},
			} {
				if err := call(); !errors.Is(err, storage.ErrKey) {
					t.Errorf("call with ../x = %v, want ErrKey", err)
				}
			}
		})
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

// TestPartialWrite checks that a write that fails partway leaves no file
// and no temporary file, and keeps the old file whole.
func TestPartialWrite(t *testing.T) {
	for _, driver := range drivers {
		t.Run(driver, func(t *testing.T) {
			cfg := storage.DefaultConfig()
			cfg.Driver = driver
			cfg.Dir = t.TempDir()
			f, err := storage.New(t.Context(), cfg, nil)
			if err != nil {
				t.Fatal(err)
			}

			ctx := t.Context()
			boom := errors.New("boom")

			// A source that fails before its first 512 bytes stores nothing.
			if _, err := f.Put(ctx, "a/new", &errReader{data: []byte("abc"), err: boom}); !errors.Is(err, boom) {
				t.Errorf("Put = %v, want boom", err)
			}

			// A source cut off with io.ErrUnexpectedEOF, inside the sniffed head
			// or after it, is a failure, never a short file.
			for _, n := range []int{3, 600, 100 << 10} {
				src := &errReader{data: bytes.Repeat([]byte("c"), n), err: io.ErrUnexpectedEOF}
				if _, err := f.Put(ctx, "a/cut", src); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("Put cut off after %d bytes = %v", n, err)
				}

				if _, _, err := f.Open(ctx, "a/cut"); !errors.Is(err, storage.ErrNotFound) {
					t.Errorf("Open after a cut-off Put of %d bytes = %v", n, err)
				}
			}

			// A new key that fails partway is not there.
			src := &errReader{data: bytes.Repeat([]byte("x"), 100<<10), err: boom}
			if _, err := f.Put(ctx, "a/new", src); !errors.Is(err, boom) {
				t.Errorf("Put = %v, want boom", err)
			}

			if _, _, err := f.Open(ctx, "a/new"); !errors.Is(err, storage.ErrNotFound) {
				t.Errorf("Open after failed Put = %v", err)
			}

			// A failed replace keeps the old file.
			if _, err := f.Put(ctx, "a/old", bytes.NewReader(pngBytes)); err != nil {
				t.Fatal(err)
			}

			src = &errReader{data: bytes.Repeat([]byte("y"), 100<<10), err: boom}
			if _, err := f.Put(ctx, "a/old", src); !errors.Is(err, boom) {
				t.Errorf("Put = %v, want boom", err)
			}

			rc, _, err := f.Open(ctx, "a/old")
			if err != nil {
				t.Fatal(err)
			}

			data, _ := io.ReadAll(rc)
			rc.Close()
			if !bytes.Equal(data, pngBytes) {
				t.Errorf("old file changed to %d bytes", len(data))
			}

			// A cancelled context stops the write.
			cctx, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := f.Put(cctx, "a/cancelled", bytes.NewReader(bytes.Repeat([]byte("z"), 4096))); !errors.Is(err, context.Canceled) {
				t.Errorf("Put with a cancelled context = %v", err)
			}

			// On disk only the old file is left: no temporary files.
			if driver == "local" {
				if got := listDir(t, cfg.Dir); !slices.Equal(got, []string{"a", "a/old"}) {
					t.Errorf("files on disk = %v", got)
				}
			}
		})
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

// TestConcurrentPut checks that writers racing on one key leave one whole
// file, and readers only ever see a whole file.
func TestConcurrentPut(t *testing.T) {
	for _, driver := range drivers {
		t.Run(driver, func(t *testing.T) {
			f := newFiles(t, driver, nil)
			ctx := t.Context()
			const size = 256 << 10
			if _, err := f.Put(ctx, "k", bytes.NewReader(bytes.Repeat([]byte{'0'}, size))); err != nil {
				t.Fatal(err)
			}

			// whole reports whether data is one writer's bytes, all of them.
			whole := func(data []byte) bool {
				return len(data) == size && bytes.Count(data, data[:1]) == size
			}

			var wg sync.WaitGroup
			errs := make([]error, 16)
			for i := range 8 {
				wg.Go(func() {
					_, errs[i] = f.Put(ctx, "k", bytes.NewReader(bytes.Repeat([]byte{byte('a' + i)}, size)))
				})
				wg.Go(func() {
					rc, _, err := f.Open(ctx, "k")
					if err != nil {
						errs[8+i] = err
						return
					}
					defer rc.Close()

					if data, _ := io.ReadAll(rc); !whole(data) {
						errs[8+i] = fmt.Errorf("reader saw %d bytes, not one whole file", len(data))
					}
				})
			}

			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Fatal(err)
			}

			rc, _, err := f.Open(ctx, "k")
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()

			if data, _ := io.ReadAll(rc); !whole(data) {
				t.Error("final file is not one whole write")
			}
		})
	}
}

// closerStore is a fakeStore with a Close method that counts its calls.
type closerStore struct {
	fakeStore
	closes int
}

func (c *closerStore) Close() error {
	c.closes++

	return nil
}

// opened is the store the test-closer driver opens.
var opened = &closerStore{}

// storeDriver is a driver whose Open returns store.
type storeDriver struct {
	name  string
	store storage.Store
}

func (d storeDriver) Name() string { return d.name }

func (d storeDriver) Open(context.Context, storage.Config) (storage.Store, error) {
	return d.store, nil
}

// TestCloseOwner checks that Close closes a store New opened, and leaves a
// store given to NewStore open: the app closes that one.
func TestCloseOwner(t *testing.T) {
	opened.closes = 0
	cfg := storage.DefaultConfig()
	cfg.Driver = "test-closer"
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil || opened.closes != 1 {
		t.Errorf("Close = %v after %d closes, want nil after 1", err, opened.closes)
	}

	// The app closes a store it gave NewStore.
	given := &closerStore{}
	g, err := storage.NewStore(cfg, given, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := g.Close(); err != nil || given.closes != 0 {
		t.Errorf("Close of a NewStore store = %v after %d closes, want nil after 0", err, given.closes)
	}

	// A driver that opens no store is refused.
	cfg.Driver = "test-nostore"
	if _, err := storage.New(t.Context(), cfg, nil); err == nil || err.Error() != "storage: Store is nil" {
		t.Errorf("New with a driver that opens no store = %v", err)
	}
}
