//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package local

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"go.vel.build/velocity/storage"
)

// TestOpenFIFO checks that Open of a named pipe planted in the folder is not
// found at once, instead of waiting for a writer.
func TestOpenFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := (driver{}).Open(t.Context(), storage.Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, _, err := s.Open(t.Context(), "pipe")
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("Open(pipe) = %v, want ErrNotFound", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Open(pipe) still waits after 5s")
	}
}
