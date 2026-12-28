package ctxio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// TestReader checks that Reader reads while its context lives and fails
// with the context's error once it is done.
func TestReader(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := &Reader{Ctx: ctx, R: strings.NewReader("abc")}
	p := make([]byte, 2)
	if n, err := r.Read(p); n != 2 || err != nil || string(p) != "ab" {
		t.Fatalf("Read = %d, %v, %q, want 2, nil, ab", n, err, p)
	}

	cancel()
	if n, err := r.Read(p); n != 0 || !errors.Is(err, context.Canceled) {
		t.Errorf("Read after cancel = %d, %v, want 0, context.Canceled", n, err)
	}

	if _, err := io.ReadAll(r); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadAll after cancel = %v, want context.Canceled", err)
	}
}

// TestCleanEOF checks that io.EOF itself is a clean end, and a wrapped one
// or another error is not.
func TestCleanEOF(t *testing.T) {
	for err, want := range map[error]bool{io.EOF: true, fmt.Errorf("cut: %w", io.EOF): false, io.ErrUnexpectedEOF: false, nil: false} {
		if got := CleanEOF(err); got != want {
			t.Errorf("CleanEOF(%v) = %v, want %v", err, got, want)
		}
	}
}
