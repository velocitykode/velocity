package validate

import (
	"strings"
	"testing"

	"go.vel.build/velocity/problem"
)

// TestSplitCap checks that split reads no more of a path than a problem
// response can hold, and still keeps a segment that ends at the cap.
func TestSplitCap(t *testing.T) {
	if got := split(strings.Repeat("a.", 1<<20)); len(got) > problem.MaxPath/2+1 {
		t.Fatalf("split kept %d segments", len(got))
	}

	long := strings.Repeat("a", problem.MaxPath)
	if got := split(long + ".b"); len(got) != 2 || got[0] != long {
		t.Fatalf("split = %d segments", len(got))
	}
}
