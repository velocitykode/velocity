package cache

import (
	"context"
	"errors"
	"sync"
)

// errFlightPanic is what waiting callers get when the call they wait on
// panics. The caller that ran it gets the panic.
var errFlightPanic = errors.New("flight: the shared call panicked")

// flightGroup runs one call per key at a time; callers that ask for the
// same key while it runs wait for it and share its result. The zero
// flightGroup is ready to use.
type flightGroup struct {
	// mu guards calls.
	mu sync.Mutex
	// calls are the running calls by key.
	calls map[string]*flightCall
}

// flightCall is one run of fn.
type flightCall struct {
	// done is closed when the call ends.
	done chan struct{}
	// val and err are its result.
	val []byte
	err error
	// cut is set when it failed after its caller's ctx ended, so the
	// result is that caller's alone.
	cut bool
}

// do runs fn for key, or waits for the run in flight and returns its result.
// When that run fails because its caller's ctx ended, do tries again. A
// waiter stops waiting when its own ctx ends.
func (g *flightGroup) do(ctx context.Context, key string, fn func(ctx context.Context) ([]byte, error)) ([]byte, error) {
	for {
		// Join the call in flight, or start one.
		g.mu.Lock()
		c, ok := g.calls[key]
		if !ok {
			c = &flightCall{done: make(chan struct{})}
			if g.calls == nil {
				g.calls = map[string]*flightCall{}
			}

			g.calls[key] = c
			g.mu.Unlock()
			g.run(ctx, key, c, fn)

			return c.val, c.err
		}

		g.mu.Unlock()

		// Wait for it, unless ctx ends first.
		select {
		case <-c.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}

		if !c.cut {
			return c.val, c.err
		}
	}
}

// run runs fn as call c and ends c, even if fn panics.
func (g *flightGroup) run(ctx context.Context, key string, c *flightCall, fn func(ctx context.Context) ([]byte, error)) {
	c.err = errFlightPanic
	defer func() {
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		close(c.done)
	}()

	c.val, c.err = fn(ctx)
	c.cut = c.err != nil && ctx.Err() != nil
}
