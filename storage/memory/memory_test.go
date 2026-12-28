package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"go.vel.build/velocity/storage"
)

// TestDriver checks the driver's name, that each Open is a new store with
// its own place, and that it makes no links of its own.
func TestDriver(t *testing.T) {
	if got := (driver{}).Name(); got != "memory" {
		t.Errorf("Name = %q, want memory", got)
	}

	a, _ := (driver{}).Open(t.Context(), storage.Config{})
	b, _ := (driver{}).Open(t.Context(), storage.Config{})
	pa, pb := a.(interface{ Place() string }).Place(), b.(interface{ Place() string }).Place()
	if !strings.HasPrefix(pa, "memory:") || pa == pb {
		t.Errorf("places = %q, %q, want two memory places", pa, pb)
	}

	if _, err := a.URL(t.Context(), "a", 1); !errors.Is(err, storage.ErrNoLinks) {
		t.Errorf("URL = %v, want ErrNoLinks", err)
	}
}

// TestRoundTrip checks Put, Open and Delete, a missing key and a cancelled
// write.
func TestRoundTrip(t *testing.T) {
	s, _ := (driver{}).Open(t.Context(), storage.Config{})
	ctx := t.Context()
	if err := s.Put(ctx, "a", strings.NewReader("hello"), storage.Info{Type: "text/plain"}); err != nil {
		t.Fatal(err)
	}

	rc, info, err := s.Open(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}

	data, _ := io.ReadAll(rc)
	if err := rc.Close(); err != nil || string(data) != "hello" || info.Key != "a" || info.Size != 5 || info.Type != "text/plain" || info.Modified.IsZero() {
		t.Errorf("Open = %q, %+v, close %v", data, info, err)
	}

	// Delete removes it, and again is not an error.
	for range 2 {
		if err := s.Delete(ctx, "a"); err != nil {
			t.Fatal(err)
		}
	}

	if _, _, err := s.Open(ctx, "a"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Open after Delete = %v, want ErrNotFound", err)
	}

	// A cancelled context stores nothing.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Put(cctx, "b", bytes.NewReader([]byte("x")), storage.Info{}); !errors.Is(err, context.Canceled) {
		t.Errorf("Put with a cancelled context = %v", err)
	}

	if _, _, err := s.Open(ctx, "b"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Open after a cancelled Put = %v", err)
	}
}

// TestPutCap checks that Put refuses a file over 64 MiB with ErrTooLarge and
// stores nothing.
func TestPutCap(t *testing.T) {
	s, _ := (driver{}).Open(t.Context(), storage.Config{})
	if err := s.Put(t.Context(), "big", io.LimitReader(zeros{}, maxPut), storage.Info{}); err != nil {
		t.Fatalf("Put of 64 MiB = %v, want nil", err)
	}

	err := s.Put(t.Context(), "big", io.LimitReader(zeros{}, maxPut+1), storage.Info{})
	if !errors.Is(err, storage.ErrTooLarge) || !strings.Contains(err.Error(), "big") {
		t.Errorf("Put over 64 MiB = %v, want ErrTooLarge naming the key", err)
	}

	if _, info, err := s.Open(t.Context(), "big"); err != nil || info.Size != maxPut {
		t.Errorf("Open = %d, %v; want the first file kept", info.Size, err)
	}
}

// zeros reads as an endless run of zero bytes.
type zeros struct{}

// Read fills p with zeros.
func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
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
	f := memFiles(t)
	_, err := f.Put(t.Context(), "a/cut.txt", &cutReader{strings.NewReader("half a file")})
	if err == nil || !strings.Contains(err.Error(), "upstream cut") {
		t.Fatalf("Put = %v, want the reader's error", err)
	}

	if _, _, err := f.Open(t.Context(), "a/cut.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Open after a cut Put = %v, want ErrNotFound", err)
	}
}

// memFiles returns storage on the memory driver.
func memFiles(t *testing.T) *storage.Files {
	t.Helper()
	cfg := storage.DefaultConfig()
	cfg.Driver = "memory"
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	return f
}
