package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// TestOneRun checks that callers asking for one key while it runs share one
// run of fn and its result, and that another key runs on its own.
func TestOneRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g flightGroup
		var runs atomic.Int64
		release := make(chan struct{})
		fn := func(context.Context) ([]byte, error) {
			runs.Add(1)
			<-release

			return []byte("v"), nil
		}

		// Start many callers, and wait until all are blocked.
		var wg sync.WaitGroup
		var bad atomic.Int64
		for range 100 {
			wg.Go(func() {
				if v, err := g.do(t.Context(), "k", fn); string(v) != "v" || err != nil {
					bad.Add(1)
				}
			})
		}

		wg.Go(func() { _, _ = g.do(t.Context(), "other", fn) })
		synctest.Wait()
		close(release)
		wg.Wait()
		if runs.Load() != 2 || bad.Load() != 0 {
			t.Errorf("runs = %d, bad = %d, want 2, 0", runs.Load(), bad.Load())
		}

		// The key is free again: the next call runs fn.
		_, _ = g.do(t.Context(), "k", fn)
		if runs.Load() != 3 {
			t.Errorf("runs = %d, want 3", runs.Load())
		}
	})
}

// TestSharedError checks that waiters get the error of the run they share.
func TestSharedError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g flightGroup
		boom := errors.New("boom")
		release := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Go(func() {
				_, errs[i] = g.do(t.Context(), "k", func(context.Context) ([]byte, error) {
					<-release

					return nil, boom
				})
			})
		}

		synctest.Wait()
		close(release)
		wg.Wait()
		for i, err := range errs {
			if !errors.Is(err, boom) {
				t.Errorf("caller %d error = %v, want boom", i, err)
			}
		}
	})
}

// TestWaiterCtx checks that a waiter whose ctx ends stops waiting, and the
// run goes on.
func TestWaiterCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g flightGroup
		release := make(chan struct{})
		var wg sync.WaitGroup
		var leader []byte
		wg.Go(func() {
			leader, _ = g.do(t.Context(), "k", func(context.Context) ([]byte, error) {
				<-release

				return []byte("v"), nil
			})
		})

		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := g.do(ctx, "k", nil); !errors.Is(err, context.Canceled) {
			t.Errorf("waiter error = %v, want Canceled", err)
		}

		close(release)
		wg.Wait()
		if string(leader) != "v" {
			t.Errorf("leader = %q, want v", leader)
		}
	})
}

// TestLeaderCut checks that when the running caller's ctx ends and fn fails,
// a waiter whose ctx is live runs fn itself.
func TestLeaderCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g flightGroup
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		var leaderErr error
		wg.Go(func() {
			_, leaderErr = g.do(ctx, "k", func(ctx context.Context) ([]byte, error) {
				<-ctx.Done()

				return nil, ctx.Err()
			})
		})

		synctest.Wait()
		var got []byte
		var err error
		wg.Go(func() {
			got, err = g.do(t.Context(), "k", func(context.Context) ([]byte, error) { return []byte("mine"), nil })
		})

		synctest.Wait()
		cancel()
		wg.Wait()
		if !errors.Is(leaderErr, context.Canceled) || string(got) != "mine" || err != nil {
			t.Errorf("leader = %v, waiter = %q, %v; want Canceled, mine, nil", leaderErr, got, err)
		}
	})
}

// TestPanic checks that the running caller gets fn's panic, waiters get
// errFlightPanic, and the key is freed.
func TestPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g flightGroup
		release := make(chan struct{})
		var wg sync.WaitGroup
		var recovered any
		wg.Go(func() {
			defer func() { recovered = recover() }()
			_, _ = g.do(t.Context(), "k", func(context.Context) ([]byte, error) {
				<-release
				panic("boom")
			})
		})

		synctest.Wait()
		var err error
		wg.Go(func() { _, err = g.do(t.Context(), "k", nil) })
		synctest.Wait()
		close(release)
		wg.Wait()
		if recovered != "boom" || !errors.Is(err, errFlightPanic) {
			t.Errorf("recovered = %v, waiter = %v; want boom, errFlightPanic", recovered, err)
		}

		if v, _ := g.do(t.Context(), "k", func(context.Context) ([]byte, error) { return []byte("v"), nil }); string(v) != "v" {
			t.Errorf("after panic = %q, want v", v)
		}
	})
}
