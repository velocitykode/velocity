package log

import (
	"errors"
	"strings"
	"testing"
)

// failing is a writer that always fails.
type failing struct{}

// Write fails.
func (failing) Write([]byte) (int, error) { return 0, errors.New("closed") }

// TestLineCapFails checks that a failed write of a cut line returns its
// error.
func TestLineCapFails(t *testing.T) {
	if _, err := (lineCap{failing{}}).Write([]byte(strings.Repeat("a", maxLine+1))); err == nil {
		t.Fatal("no error")
	}
}
