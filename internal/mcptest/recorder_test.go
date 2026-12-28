package mcptest

import (
	"fmt"
	"strings"
	"testing"
)

// recorder is a T that keeps what a test reports instead of failing, and
// ends the goroutine on a Fatal as testing does.
type recorder struct {
	*testing.T
	msgs *[]string
}

// Helper does nothing.
func (r recorder) Helper() {}

// Error keeps the message.
func (r recorder) Error(args ...any) { *r.msgs = append(*r.msgs, fmt.Sprint(args...)) }

// Errorf keeps the message.
func (r recorder) Errorf(format string, args ...any) {
	*r.msgs = append(*r.msgs, fmt.Sprintf(format, args...))
}

// Fatal keeps the message and ends the goroutine.
func (r recorder) Fatal(args ...any) {
	r.Error(args...)
	r.T.SkipNow()
}

// Fatalf keeps the message and ends the goroutine.
func (r recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	r.T.SkipNow()
}

// record runs test in a subtest with a recorder and returns what it
// reported.
func record(t *testing.T, test func(t testing.TB)) []string {
	t.Helper()

	// Run it in a subtest, which a Fatal ends.
	var msgs []string
	t.Run("recorded", func(t *testing.T) { test(recorder{T: t, msgs: &msgs}) })

	return msgs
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
