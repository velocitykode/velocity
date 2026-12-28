package cache

import (
	"context"
	"time"

	"go.vel.build/velocity/internal/probe"
)

// Write is the before event of a Set or a Delete on a space. A listener's
// error stops the write and comes back from the call.
type Write struct {
	// Space is the space's name.
	Space string
	// Op is set or delete.
	Op string
	// Key is the key within the space.
	Key string
}

// Hit is the after event of a Get that found its key.
type Hit struct {
	// Space is the space's name.
	Space string
	// Duration is how long the Get took.
	Duration time.Duration
}

// Missed is the after event of a Get that did not find its key.
type Missed struct {
	// Space is the space's name.
	Space string
	// Duration is how long the Get took.
	Duration time.Duration
}

// Wrote is the after event of a Set or a Delete that succeeded.
type Wrote struct {
	// Space is the space's name.
	Space string
	// Op is set or delete.
	Op string
	// Duration is how long it took.
	Duration time.Duration
}

// The cache event points.
var (
	writeCheck = probe.NewBefore[Write]()
	hit        = probe.NewAfter[Hit](nil)
	missed     = probe.NewAfter[Missed](nil)
	wrote      = probe.NewAfter[Wrote](nil)
)

// checkWrite runs the Write listeners for op on key of s.
func (s *Space) checkWrite(ctx context.Context, op, key string) error {
	if !writeCheck.On() {
		return nil
	}

	return writeCheck.Check(ctx, Write{Space: s.name, Op: op, Key: key})
}

// since returns the time now when a listener waits for an after event of
// the cache, else the zero time.
func since() time.Time {
	if hit.On() || missed.On() || wrote.On() {
		return time.Now()
	}

	return time.Time{}
}

// got emits Hit or Missed for a Get on s that started at start.
func (s *Space) got(ctx context.Context, start time.Time, ok bool, err error) {
	switch {
	case err != nil:
	case ok && hit.On():
		hit.Emit(ctx, Hit{Space: s.name, Duration: time.Since(start)})
	case !ok && missed.On():
		missed.Emit(ctx, Missed{Space: s.name, Duration: time.Since(start)})
	}
}

// wroteKey emits Wrote for op on s that started at start, when it worked.
func (s *Space) wroteKey(ctx context.Context, op string, start time.Time, err error) {
	if err == nil && wrote.On() {
		wrote.Emit(ctx, Wrote{Space: s.name, Op: op, Duration: time.Since(start)})
	}
}
