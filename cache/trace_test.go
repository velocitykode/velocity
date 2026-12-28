package cache

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.vel.build/velocity/internal/span"
	"go.vel.build/velocity/internal/testkit"
)

// TestTrace checks the span of each call inside a trace: its name, space,
// hit, error, and the spans a Remember fn opens under it.
func TestTrace(t *testing.T) {
	c, err := NewStore(DefaultConfig(), newFake())
	if err != nil {
		t.Fatal(err)
	}

	tr, spans := testkit.Tracer(t)
	sink := span.SinkOf(tr)
	ctx, rec := sink.Start(t.Context(), span.Command, "", "")
	rec.Name = "cmd"

	// One call of each kind, a miss, a hit and a refused key.
	s := c.Space("users")
	s.Get(ctx, "a")
	s.Set(ctx, "a", []byte("1"), 0)
	s.Get(ctx, "a")
	s.Count(ctx, "n", time.Minute)
	s.Delete(ctx, "a")
	s.Set(ctx, "", nil, 0)
	s.Delete(ctx, "")
	Remember(ctx, s, "r", 0, String, func(ctx context.Context) (string, error) {
		s.Get(ctx, "inner")
		return "v", nil
	})
	Remember(ctx, s, "bad", 0, String, func(context.Context) (string, error) { return "", errors.New("x") })
	sink.Finish(rec, 0, span.OK)

	got := spans.Wait(t, tr)
	names := []string{}
	for _, sd := range got[1:] {
		names = append(names, sd.Name)
	}

	want := []string{"cache get", "cache set", "cache get", "cache count", "cache delete", "cache set", "cache delete", "cache remember", "cache get", "cache remember"}
	if len(names) != len(want) {
		t.Fatalf("spans %v, want %v", names, want)
	}

	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("spans %v, want %v", names, want)
		}
	}

	miss, hit, refused, remember, inner, failed := got[1], got[3], got[6], got[8], got[9], got[10]
	switch {
	case testkit.Attr(miss, "velocity.cache.hit").Bool(), !testkit.Attr(hit, "velocity.cache.hit").Bool():
		t.Fatal("hit and miss mixed up")
	case testkit.Attr(hit, "velocity.cache.space").String() != "users":
		t.Fatalf("space = %v", testkit.Attr(hit, "velocity.cache.space"))
	case !refused.Failed, !failed.Failed, remember.Failed:
		t.Fatal("errors not marked")
	case inner.Parent != remember.SpanID:
		t.Fatal("the fn's span is not under remember")
	}
}
