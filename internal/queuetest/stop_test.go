package queuetest

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"go.vel.build/velocity/log"
	"go.vel.build/velocity/queue"
)

// init registers the driver whose store a test makes wrong.
func init() { queue.Register(badDriver{}) }

// opened makes the store the bad driver opens; a test sets it.
var opened func() queue.Store

// badDriver opens the store opened makes.
type badDriver struct{}

// Name returns queuetest-bad.
func (badDriver) Name() string { return "queuetest-bad" }

// Open returns the store opened makes.
func (badDriver) Open(context.Context, queue.Config) (queue.Store, error) { return opened(), nil }

// onBad returns the settings of the bad driver, whose stores are memory
// stores made wrong by b, nil for none.
func onBad(t testing.TB, b func() *bad) queue.Config {
	t.Helper()

	// Each store the driver opens is a new memory store, made wrong.
	opened = func() queue.Store {
		s := &bad{}
		if b != nil {
			s = b()
		}

		s.Store = memory(t)

		return s
	}

	cfg := queue.DefaultConfig()
	cfg.Driver = "queuetest-bad"

	return cfg
}

// replaceLog makes newLog fail for the test, and restores it after.
func replaceLog(t *testing.T) {
	saved := newLog
	t.Cleanup(func() { newLog = saved })
	newLog = func(log.Config, io.Writer) (*log.Logger, error) { return nil, errors.New("no logger") }
}

// shifted returns a bad store that reports one more attempt than each
// claim made, and takes it back on each end.
func shifted() *bad {
	back := func(r queue.Record) queue.Record {
		r.Attempts--

		return r
	}

	return &bad{
		claim: func(s queue.Store, ctx context.Context, queues []string, leases map[string]time.Duration, n int) ([]queue.Record, error) {
			got, err := s.Claim(ctx, queues, leases, n)

			return attempts1(got), err
		},
		done: func(s queue.Store, ctx context.Context, r queue.Record) (bool, error) { return s.Done(ctx, back(r)) },
		fail: func(s queue.Store, ctx context.Context, r queue.Record, msg string) (bool, error) {
			return s.Fail(ctx, back(r), msg)
		},
	}
}

// attempts1 adds one to the attempts of each of got.
func attempts1(got []queue.Record) []queue.Record {
	for i := range got {
		got[i].Attempts++
	}

	return got
}

// TestStopJobNotices checks that StopJob passes a store that gets nothing
// wrong, and fails one that gets its check wrong.
func TestStopJobNotices(t *testing.T) {
	cases := map[string]struct {
		bad  func() *bad
		want []string
	}{
		"ok": {},
		"push": {bad: func() *bad {
			return &bad{push: func(queue.Store, context.Context, ...queue.Record) error { return errBroken }}
		}, want: []string{"queue: push welcome_mail: broken"}},
		"work": {bad: claimWith(nil, func(queue.Store, int, []queue.Record) []queue.Record { return nil }), want: []string{"Work = 0"}},
		"failed": {bad: func() *bad {
			return &bad{failed: func(queue.Store, context.Context, int) ([]queue.Record, error) { return nil, nil }}
		}, want: []string{"Failed = []"}},
		"errors": {bad: func() *bad {
			return &bad{failed: func(s queue.Store, ctx context.Context, n int) ([]queue.Record, error) {
				got, err := s.Failed(ctx, n)
				for i := range got {
					got[i].LastError = "x"
				}

				return got, err
			}}
		}, want: []string{"failed jobs = "}},
		"counts": {bad: func() *bad {
			return &bad{counts: func(queue.Store, context.Context) ([]queue.Count, error) { return nil, nil }}
		}, want: []string{"Counts = []"}},
		"revive": {bad: reviveWhen(func(int64, string) bool { return true }), want: []string{"Revive = 0"}},
		"work again": {bad: func() *bad {
			return &bad{revive: func(queue.Store, context.Context, int64, string) (int64, error) { return 1, nil }}
		}, want: []string{"Work after retry = 0"}},
		"event counts": {bad: shifted, want: []string{`lacks "attempts=1"`, "Failed events = "}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := record(t, func(t testing.TB) { stopJob(t, onBad(t, c.bad), nil) })
			if !prefixed(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}

	// A logger that cannot be made.
	t.Run("logger", func(t *testing.T) {
		replaceLog(t)
		if got := record(t, func(t testing.TB) { stopJob(t, onBad(t, nil), nil) }); !prefixed(got, []string{"no logger"}) {
			t.Errorf("got %q", got)
		}
	})

	// A driver that is not there.
	cfg := queue.DefaultConfig()
	cfg.Driver = "nope"
	if got := record(t, func(t testing.TB) { stopJob(t, cfg, nil) }); !prefixed(got, []string{"queue: no driver"}) {
		t.Errorf("no driver: %q", got)
	}
}

// TestHasNotices checks that has fails for each string it lacks.
func TestHasNotices(t *testing.T) {
	if got := record(t, func(t testing.TB) { has(t, "abc", "b", "x", "y") }); !prefixed(got, []string{`lacks "x"`, `lacks "y"`}) {
		t.Errorf("got %q", got)
	}
}
