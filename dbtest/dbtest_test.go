package dbtest_test

import (
	"fmt"
	"testing"
	"testing/fstest"

	"go.vel.build/velocity/dbtest"
)

// recorder is a testing.TB that keeps what Fatalf says and ends the
// goroutine, as the testing package does.
type recorder struct {
	testing.TB
	msg string
}

// Helper does nothing.
func (r *recorder) Helper() {}

// Fatalf keeps the message and ends the goroutine.
func (r *recorder) Fatalf(format string, args ...any) {
	r.msg = fmt.Sprintf(format, args...)
	r.TB.SkipNow()
}

// TestNewNoDriver checks that New, with no SQLite driver linked, fails the
// test naming the package to import.
func TestNewNoDriver(t *testing.T) {
	r := &recorder{}
	t.Run("new", func(t *testing.T) {
		r.TB = t
		dbtest.New(r, fstest.MapFS{})
		t.Error("New returned")
	})

	if want := `dbtest: db: no driver sqlite: import _ "go.vel.build/velocity/db/sqlite"`; r.msg != want {
		t.Errorf("got %q; want %q", r.msg, want)
	}
}
