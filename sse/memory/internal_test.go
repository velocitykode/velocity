package memory

import (
	"strconv"
	"testing"
	"time"

	"go.vel.build/velocity/sse"
)

// TestKeptCap checks that the store keeps at most 2000 events, and that
// Since finds a kept one by its number and refuses one dropped or unknown.
func TestKeptCap(t *testing.T) {
	s := &store{keep: time.Hour, wake: make(chan struct{})}
	for range 2001 {
		if err := s.Publish(t.Context(), sse.Message{Channel: "a", Name: "e"}); err != nil {
			t.Fatal(err)
		}
	}

	if len(s.events) != 2000 || s.events[0].seq != 2 {
		t.Fatalf("kept %d events from %d", len(s.events), s.events[0].seq)
	}

	for _, tt := range []struct {
		id   string
		gone bool
	}{{"1", true}, {"2", false}, {"1990", false}, {"2001", false}, {"9999", true}, {"x", true}} {
		msgs, err := s.Since(t.Context(), tt.id, []string{"a"}, 100)
		if (err == sse.ErrGone) != tt.gone || (!tt.gone && len(msgs) != min(100, 2001-mustInt(tt.id))) {
			t.Errorf("Since(%s) = %d, %v", tt.id, len(msgs), err)
		}
	}
}

// mustInt parses s, or 0.
func mustInt(s string) int {
	n, _ := strconv.Atoi(s)

	return n
}
