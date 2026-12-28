package session

import (
	"strings"
	"testing"
)

// testID is a valid ID made from one repeated hex digit.
func testID(c byte) string { return strings.Repeat(string(c), 2*idBytes) }

func TestNewID(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		id := newID()
		if !ValidID(id) || seen[id] {
			t.Fatalf("newID = %q: invalid or repeated", id)
		}

		seen[id] = true
	}
}

func TestValidID(t *testing.T) {
	good := []string{testID('a'), testID('0'), newID()}
	bad := []string{
		"", testID('a')[1:], testID('a') + "a", strings.ToUpper(newID()), testID('g'),
		"../" + testID('a')[3:], testID('a')[:63] + "/", testID('a')[:63] + "\x00", testID('a')[:62] + "é",
	}

	for _, id := range good {
		if !ValidID(id) {
			t.Errorf("ValidID(%q) = false", id)
		}
	}

	for _, id := range bad {
		if ValidID(id) {
			t.Errorf("ValidID(%q) = true", id)
		}
	}
}
