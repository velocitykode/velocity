package queuetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"go.vel.build/velocity/queue"
)

// errBroken is the error a broken store returns.
var errBroken = errors.New("broken")

// recorder is a T that keeps what a test reports instead of failing, and
// ends the goroutine on a Fatal as testing does.
type recorder struct {
	testing.TB
	mu   sync.Mutex
	msgs []string
	// ctx, when set, is the context Context returns.
	ctx context.Context
	// dir, when set, is the folder TempDir returns.
	dir string
}

// Context returns ctx, or the test's context.
func (r *recorder) Context() context.Context {
	if r.ctx != nil {
		return r.ctx
	}

	return r.TB.Context()
}

// TempDir returns dir, or a new folder of the test's.
func (r *recorder) TempDir() string {
	if r.dir != "" {
		return r.dir
	}

	return r.TB.TempDir()
}

// Helper does nothing.
func (r *recorder) Helper() {}

// Error keeps the message.
func (r *recorder) Error(args ...any) { r.add(fmt.Sprint(args...)) }

// Errorf keeps the message.
func (r *recorder) Errorf(format string, args ...any) { r.add(fmt.Sprintf(format, args...)) }

// Fatal keeps the message and ends the goroutine.
func (r *recorder) Fatal(args ...any) {
	r.Error(args...)
	r.TB.SkipNow()
}

// Fatalf keeps the message and ends the goroutine.
func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	r.TB.SkipNow()
}

// Bubble runs f in a synctest bubble with r on the bubble's T, then puts
// r's T back.
func (r *recorder) Bubble(f func(t T)) {
	outer := r.TB
	defer func() { r.TB = outer }()
	synctest.Test(outer.(*testing.T), func(t *testing.T) {
		r.TB = t
		f(r)
	})
}

// add keeps msg.
func (r *recorder) add(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
}

// got returns the messages kept.
func (r *recorder) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.msgs
}

// record runs f in a subtest with a recorder and returns what it reported.
func record(t *testing.T, f func(t testing.TB)) []string {
	t.Helper()

	return recordOn(t, &recorder{}, f)
}

// recordOn is record with the recorder r.
func recordOn(t *testing.T, r *recorder, f func(t testing.TB)) []string {
	t.Helper()

	// Run it in a subtest, which a Fatal ends.
	t.Run("recorded", func(t *testing.T) {
		r.TB = t
		f(r)
	})

	return r.got()
}

// recordSynced is record on a fake clock: f runs in a bubble, after setup
// runs outside it.
func recordSynced[S any](t *testing.T, setup func(t testing.TB) S, f func(t testing.TB, s S)) []string {
	t.Helper()

	// Run it in a subtest, which a Fatal ends.
	r := &recorder{}
	t.Run("recorded", func(t *testing.T) {
		s := setup(t)
		synctest.Test(t, func(t *testing.T) {
			r.TB = t
			f(r, s)
		})
	})

	return r.got()
}

// prefixed reports whether msgs are as many as want, each starting with its
// want.
func prefixed(msgs, want []string) bool {
	if len(msgs) != len(want) {
		return false
	}

	for i, m := range msgs {
		if !strings.HasPrefix(m, want[i]) {
			return false
		}
	}

	return true
}

// memory returns a new, empty store of the suite's memory driver.
func memory(testing.TB) queue.Store { return &mem{} }
