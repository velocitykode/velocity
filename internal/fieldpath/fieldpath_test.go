package fieldpath

import (
	"slices"
	"strings"
	"testing"

	"go.vel.build/velocity/problem"
)

func TestCut(t *testing.T) {
	long := strings.Repeat("a", problem.MaxPath)
	for _, tc := range []struct {
		name string
		path []string
		want []string
	}{
		{"nil", nil, nil},
		{"short", []string{"user", "name"}, []string{"user", "name"}},
		{"exact", []string{long}, []string{long}},
		{"one byte over", []string{long + "a"}, []string{}},
		{"ancestor", []string{"user", long}, []string{"user"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Cut(tc.path); !slices.Equal(got, tc.want) {
				t.Fatalf("Cut = %q, want %q", got, tc.want)
			}
		})
	}
}
