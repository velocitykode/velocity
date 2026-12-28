// Package local is the local driver for storage. Importing this package
// registers the local driver; Config.Driver local selects it, which
// velocity.New sets from the app's StorageDriver field.
//
// It keeps files in Config.Dir, through an os.Root so no key leaves it, and
// makes the folder on first use. Links are sealed tokens storage makes.
package local

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/storage"
	"go.vel.build/velocity/storage/internal/ctxio"
)

func init() { storage.Register(driver{}) }

// driver opens a folder as a store.
type driver struct{}

// Name returns local.
func (driver) Name() string { return "local" }

// Open returns the store in cfg.Dir. It touches no disk.
func (driver) Open(_ context.Context, cfg storage.Config) (storage.Store, error) {
	if cfg.Dir == "" {
		return nil, config.Invalid("storage", "Dir", cfg.Dir, "must be set")
	}

	return &local{dir: cfg.Dir}, nil
}

// The modes of what the local driver makes: the app's user reads and writes,
// its group reads, nobody else.
const (
	// fileMode is the mode of each file.
	fileMode = 0o640
	// dirMode is the mode of each folder.
	dirMode = 0o750
)

// sniffLen is the most bytes http.DetectContentType considers.
const sniffLen = 512

// local keeps files in a folder, through an os.Root so no key leaves it.
type local struct {
	// dir is the folder.
	dir string
	// mu guards root.
	mu sync.Mutex
	// root is dir opened, on first use.
	root *os.Root
}

// open returns the root, making and opening dir on first use, so New
// touches no disk.
func (l *local) open() (*os.Root, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.root != nil {
		return l.root, nil
	}

	// Make the folder if it is missing, then open it as the root.
	if err := os.MkdirAll(l.dir, dirMode); err != nil {
		return nil, fmt.Errorf("storage: local: %w", err)
	}

	root, err := os.OpenRoot(l.dir)
	if err != nil {
		return nil, fmt.Errorf("storage: local: %w", err)
	}

	l.root = root

	return root, nil
}

// Place names the absolute folder, so a sealed link opens only this folder.
func (l *local) Place() string {
	// Abs fails only when the working folder is gone; keep dir then.
	dir, _ := filepath.Abs(l.dir)

	return "local:" + cmp.Or(dir, l.dir)
}

// Close closes the folder; the next call opens it again.
func (l *local) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Nothing is open before the first call.
	if l.root == nil {
		return nil
	}

	err := l.root.Close()
	l.root = nil

	return err
}

// Put writes r to a hidden temporary file beside key, then renames it into
// place, so a reader sees the old file or the whole new one.
func (l *local) Put(ctx context.Context, key string, r io.Reader, _ storage.Info) error {
	root, err := l.open()
	if err != nil {
		return err
	}

	// Make the key's folders. A file where a folder must go is a clash.
	dir := path.Dir(key)
	if err := root.MkdirAll(dir, dirMode); err != nil {
		if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%w: %s: %w", storage.ErrKeyClash, key, err)
		}

		return fmt.Errorf("storage: local: %w", err)
	}

	// A folder where the file must go is a clash too.
	if st, err := root.Lstat(key); err == nil && st.IsDir() {
		return fmt.Errorf("%w: %s is a folder", storage.ErrKeyClash, key)
	}

	// Write a temporary file. Its name starts with a dot, which no key does.
	tmp := path.Join(dir, "."+strings.ToLower(rand.Text())+".tmp")
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return fmt.Errorf("storage: local: %w", err)
	}

	_, err = io.Copy(f, &ctxio.Reader{Ctx: ctx, R: r})
	if err == nil {
		err = f.Sync()
	}

	if cerr := f.Close(); err == nil {
		err = cerr
	}

	// Rename it into place, or remove it.
	if err == nil {
		err = root.Rename(tmp, key)
	}

	if err != nil {
		root.Remove(tmp)
		return fmt.Errorf("storage: local: put %s: %w", key, err)
	}

	return nil
}

// Open opens the file under key and sniffs its type from its first bytes.
func (l *local) Open(_ context.Context, key string) (io.ReadSeekCloser, storage.Info, error) {
	root, err := l.open()
	if err != nil {
		return nil, storage.Info{}, err
	}

	// Open the file without waiting, so a named pipe in the folder is
	// refused below instead of holding the call. Any failure, such as a
	// missing key, a path under a file or a link out of the folder, is not
	// found; the cause is kept.
	f, err := root.OpenFile(key, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, storage.Info{}, fmt.Errorf("%w: %s: %w", storage.ErrNotFound, key, err)
	}

	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fmt.Errorf("%w: %s is not a file", storage.ErrNotFound, key)
	}

	// Sniff the type without moving the offset.
	head := make([]byte, sniffLen)
	n := 0
	if err == nil {
		n, err = f.ReadAt(head, 0)
		if ctxio.CleanEOF(err) {
			err = nil
		}
	}

	if err != nil {
		f.Close()
		return nil, storage.Info{}, err
	}

	return f, storage.Info{Key: key, Size: st.Size(), Type: http.DetectContentType(head[:n]), Modified: st.ModTime()}, nil
}

// Delete removes the file under key.
func (l *local) Delete(_ context.Context, key string) error {
	root, err := l.open()
	if err != nil {
		return err
	}

	// A missing key, a path under a file, or a folder holds no file.
	st, err := root.Lstat(key)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || err == nil && st.IsDir() {
		return nil
	}

	if err == nil {
		err = root.Remove(key)
	}

	if err != nil {
		return fmt.Errorf("storage: local: %w", err)
	}

	return nil
}

// URL returns storage.ErrNoLinks: local links are sealed tokens Files makes.
func (*local) URL(context.Context, string, time.Duration) (string, error) {
	return "", storage.ErrNoLinks
}
