package fake

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

// TestLists checks that each list is sorted, has no repeats and holds only
// the letters Email, Username, Sentence and URL can use as they are.
func TestLists(t *testing.T) {
	name := regexp.MustCompile(`^[A-Z][A-Za-z]+$`)
	word := regexp.MustCompile(`^[a-z]{2,}$`)
	for _, l := range []struct {
		label string
		items []string
		re    *regexp.Regexp
		min   int
	}{
		{"firstNames", firstNames, name, 1000},
		{"lastNames", lastNames, name, 1000},
		{"lorem", lorem, word, 1000},
	} {
		if len(l.items) < l.min {
			t.Errorf("%s has %d items; want at least %d", l.label, len(l.items), l.min)
		}

		if !slices.IsSorted(l.items) || len(slices.Compact(slices.Clone(l.items))) != len(l.items) {
			t.Errorf("%s is not sorted or repeats an item", l.label)
		}

		for _, s := range l.items {
			if !l.re.MatchString(s) {
				t.Errorf("%s has %q", l.label, s)
			}
		}
	}
}

// TestOwnSource checks that the package names nothing of math/rand/v2 but
// New, NewPCG and Rand, so each Faker draws only on its own source.
func TestOwnSource(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}

		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}

			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "rand" && !slices.Contains([]string{"New", "NewPCG", "Rand"}, sel.Sel.Name) {
				t.Errorf("%s: rand.%s", fset.Position(sel.Pos()), sel.Sel.Name)
			}

			return true
		})
	}
}
