package apptest

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

// recorder is a T that keeps what a test reports instead of failing, and
// ends the goroutine on a Fatal as testing does.
type recorder struct {
	testing.TB
	mu   sync.Mutex
	msgs []string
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

// add keeps msg.
func (r *recorder) add(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
}

// record runs f in a subtest with a recorder and returns what it reported.
func record(t *testing.T, f func(t testing.TB)) []string {
	t.Helper()

	// Run it in a subtest, which a Fatal ends.
	r := &recorder{}
	t.Run("recorded", func(t *testing.T) {
		r.TB = t
		f(r)
	})

	return r.msgs
}

// TestNewFails checks that New fails the test when the app cannot start.
func TestNewFails(t *testing.T) {
	got := record(t, func(t testing.TB) { New(t, nil, map[string]any{"CacheDriver": "nope"}) })
	if len(got) != 1 || !strings.Contains(got[0], "nope") {
		t.Errorf("got %q", got)
	}
}
