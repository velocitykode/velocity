package memory

import (
	"strconv"
	"testing"
	"time"

	"go.vel.build/velocity/cache"
)

// TestMemoryBoundHolds writes many more distinct keys than MaxBytes holds,
// for each value size, and checks that the memory driver's accounted cost
// never passes MaxBytes and the newest key is kept.
func TestMemoryBoundHolds(t *testing.T) {
	const max = 2 << 20
	for _, tc := range []struct {
		name string
		n    int
		size int
	}{
		{"tiny values", 30_000, 1},
		{"small values", 30_000, 16},
		{"1 KiB values", 4_000, 1 << 10},
		{"max values", 8, cache.MaxValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, m := newCache(t, max)

			// Write every key, each one new.
			s := c.Space("flood")
			value := make([]byte, tc.size)
			ctx := t.Context()
			last := ""
			for i := range tc.n {
				last = "user-" + strconv.Itoa(i) + "@example.com"
				if err := s.Set(ctx, last, value, time.Hour); err != nil {
					t.Fatal(err)
				}
			}

			// The bound holds, and the newest key is there.
			if m.used > max {
				t.Errorf("accounted %d B, over the bound %d", m.used, max)
			}

			if _, ok, err := s.Get(ctx, last); !ok || err != nil {
				t.Errorf("newest key: %v, %v", ok, err)
			}
		})
	}
}

// TestCountFloodOneSpace floods distinct counts in one space, alone and with
// values, and checks that no budget or share passes its bound, a live count
// in another space never resets, and new counts there still work.
func TestCountFloodOneSpace(t *testing.T) {
	const max = 256 << 10
	for _, values := range []bool{false, true} {
		t.Run(map[bool]string{false: "counts only", true: "counts and values"}[values], func(t *testing.T) {
			c, m := newCache(t, max)

			// The victim's count before the flood.
			ctx := t.Context()
			logins, signup, junk := c.Space("login-attempts"), c.Space("signup"), c.Space("junk")
			for range 5 {
				if _, err := logins.Count(ctx, "jane@example.com", time.Hour); err != nil {
					t.Fatal(err)
				}
			}

			// Flood: a new signup count each step, and a new value when
			// asked; every 500 steps, count the victim and a new login.
			const n = 5_000
			want, full := int64(5), 0
			value := make([]byte, 16)
			for i := range n {
				key := "user-" + strconv.Itoa(i) + "@example.com"
				if _, err := signup.Count(ctx, key, time.Hour); err != nil {
					full++
				}

				if values {
					if err := junk.Set(ctx, key, value, time.Hour); err != nil {
						t.Fatal(err)
					}
				}

				if i%500 == 0 {
					want++
					if got, err := logins.Count(ctx, "jane@example.com", time.Hour); got != want || err != nil {
						t.Fatalf("victim count = %d, %v, want %d", got, err, want)
					}

					if got, err := logins.Count(ctx, "new-"+key, time.Hour); got != 1 || err != nil {
						t.Fatalf("new login count = %d, %v, want 1", got, err)
					}
				}
			}

			// The flood reached the space's share, and every bound held.
			share := m.countMax / spaceShare
			if full == 0 {
				t.Error("the flood never filled the signup share")
			}

			if m.spaceUsed["cache:signup"] > share || m.spaceUsed["cache:login-attempts"] > share {
				t.Errorf("a space is over its share %d: %v", share, m.spaceUsed)
			}

			if m.countUsed > m.countMax || m.used > m.max {
				t.Errorf("over a bound: counts %d/%d, values %d/%d", m.countUsed, m.countMax, m.used, m.max)
			}
		})
	}
}

// TestCountFloodAllSpaces floods five spaces in turn until the whole count
// budget is full, and checks that the budget and every share hold and a
// count made before the flood still counts exactly.
func TestCountFloodAllSpaces(t *testing.T) {
	c, m := newCache(t, 256<<10)

	// The victim's count before the flood.
	ctx := t.Context()
	logins := c.Space("login-attempts")
	for range 5 {
		if _, err := logins.Count(ctx, "jane@example.com", time.Hour); err != nil {
			t.Fatal(err)
		}
	}

	// Flood five spaces in turn; count the victim every 500 steps.
	spaces := make([]*cache.Space, 5)
	for i := range spaces {
		spaces[i] = c.Space("flood" + strconv.Itoa(i))
	}

	const n = 5_000
	want, full := int64(5), 0
	for i := range n {
		if _, err := spaces[i%5].Count(ctx, "user-"+strconv.Itoa(i)+"@example.com", time.Hour); err != nil {
			full++
		}

		if i%500 == 0 {
			want++
			if got, err := logins.Count(ctx, "jane@example.com", time.Hour); got != want || err != nil {
				t.Fatalf("victim count = %d, %v, want %d", got, err, want)
			}
		}
	}

	// The budget filled, and it and every share held.
	share := m.countMax / spaceShare
	if full == 0 {
		t.Error("the flood never filled the budget")
	}

	for sp, used := range m.spaceUsed {
		if used > share {
			t.Errorf("space %s holds %d B, over its share %d", sp, used, share)
		}
	}

	if m.countUsed > m.countMax {
		t.Errorf("over the budget: counts %d/%d", m.countUsed, m.countMax)
	}
}
