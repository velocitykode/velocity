package problem

import (
	"errors"
	"fmt"
	"testing"

	"go.vel.build/velocity/internal/probtext"
)

// TestText checks that probtext.Of reads a New error's own text and
// nothing else, not even an error wrapping one.
func TestText(t *testing.T) {
	err := New(NotFound, "no such order")
	if s, ok := probtext.Of(err); !ok || s != "no such order" {
		t.Fatalf("Of(New) = %q, %v", s, ok)
	}

	for _, e := range []error{fmt.Errorf("refund 7: %w", err), errors.New("x"), NotFound} {
		if s, ok := probtext.Of(e); ok || s != "" {
			t.Fatalf("Of(%v) = %q, %v", e, s, ok)
		}
	}
}
