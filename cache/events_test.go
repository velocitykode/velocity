package cache

import (
	"context"
	"errors"
	"testing"

	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/testkit"
)

// TestEvents checks Write before each Set, Delete and Remember store, an
// error that stops it, and Hit, Missed and Wrote after.
func TestEvents(t *testing.T) {
	c, err := NewStore(DefaultConfig(), newFake())
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	s := c.Space("users")

	// Writes to key "locked" are refused.
	locked := errors.New("locked")
	var writes []Write
	var hits testkit.Got[Hit]
	var misses testkit.Got[Missed]
	var wrote testkit.Got[Wrote]
	stop := testkit.Events(t,
		event.Before(func(_ context.Context, w Write) error {
			writes = append(writes, w)
			if w.Key == "locked" {
				return locked
			}

			return nil
		}),
		hits.Listener(), misses.Listener(), wrote.Listener(),
	)

	s.Get(ctx, "a")
	s.Set(ctx, "a", []byte("1"), 0)
	s.Get(ctx, "a")
	s.Get(ctx, "")
	s.Delete(ctx, "a")
	if err := s.Set(ctx, "locked", nil, 0); err != locked {
		t.Fatalf("Set = %v, want locked", err)
	}

	if err := s.Delete(ctx, "locked"); err != locked {
		t.Fatalf("Delete = %v, want locked", err)
	}

	Remember(ctx, s, "r", 0, String, func(context.Context) (string, error) { return "v", nil })
	Remember(ctx, s, "r", 0, String, func(context.Context) (string, error) { return "v", nil })
	if _, err := Remember(ctx, s, "locked", 0, String, func(context.Context) (string, error) { return "v", nil }); err != locked {
		t.Fatalf("Remember = %v, want locked", err)
	}
	stop()

	if len(writes) != 6 || writes[0] != (Write{Space: "users", Op: "set", Key: "a"}) || writes[1].Op != "delete" || writes[4] != (Write{"users", "set", "r"}) {
		t.Fatalf("writes %+v", writes)
	}

	if h, m, w := hits.List(), misses.List(), wrote.List(); len(h) != 2 || h[0].Space != "users" || len(m) != 3 || len(w) != 3 || w[0].Op != "set" || w[1].Op != "delete" || w[2].Op != "set" {
		t.Fatalf("hits %+v, misses %+v, wrote %+v", h, m, w)
	}
}
