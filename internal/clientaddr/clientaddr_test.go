package clientaddr

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

// TestWithFrom checks that From returns what With stored, and nothing
// from a context without it.
func TestWithFrom(t *testing.T) {
	if a, ok := From(t.Context()); ok || a.IsValid() {
		t.Errorf("From(empty) = %v, %v", a, ok)
	}

	want := netip.MustParseAddr("203.0.113.7")
	if a, ok := From(With(t.Context(), want)); !ok || a != want {
		t.Errorf("From(With) = %v, %v", a, ok)
	}
}

// TestWalk checks the walk from the right to the first untrusted address.
func TestWalk(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/16"), netip.MustParsePrefix("2001:db8:ffff::/48")}
	cases := []struct {
		peer string
		xff  []string
		want string
	}{
		{"203.0.113.7", []string{"198.51.100.1"}, "203.0.113.7"},
		{"10.0.1.5", []string{"6.6.6.6, 203.0.113.7"}, "203.0.113.7"},
		{"10.0.1.5", []string{"203.0.113.7, 10.0.2.9"}, "203.0.113.7"},
		{"10.0.1.5", []string{"6.6.6.6", "203.0.113.7", "10.0.2.9"}, "203.0.113.7"},
		{"2001:db8:ffff::1", []string{"[2001:db8:5::9]:80"}, "2001:db8:5::9"},
		{"10.0.1.5", []string{"203.0.113.7, junk, 10.0.2.9"}, "10.0.2.9"},
		{"10.0.1.5", nil, "10.0.1.5"},
		{"10.0.1.5", []string{"10.0.3.3, 10.0.2.2"}, "10.0.3.3"},
	}
	for _, c := range cases {
		if got := Walk(netip.MustParseAddr(c.peer), c.xff, trusted); got.String() != c.want {
			t.Errorf("Walk(%s, %q) = %s, want %s", c.peer, c.xff, got, c.want)
		}
	}
}

// TestParse checks each form of a peer or an entry.
func TestParse(t *testing.T) {
	cases := []struct{ in, want string }{
		{"203.0.113.7:5000", "203.0.113.7"},
		{" 203.0.113.7 ", "203.0.113.7"},
		{"[2001:db8::1]:443", "2001:db8::1"},
		{"[2001:db8::1]", "2001:db8::1"},
		{"[::ffff:203.0.113.7]:80", "203.0.113.7"},
		{"fe80::1%en0", "fe80::1"},
		{"[203.0.113.7]", ""},
		{"[2001:db8::1", ""},
		{"[junk]", ""},
		{"junk", ""},
		{"", ""},
	}
	for _, c := range cases {
		a, ok := Parse(c.in)
		if got := map[bool]string{true: a.String(), false: ""}[ok]; got != c.want {
			t.Errorf("Parse(%q) = %v, %v, want %q", c.in, a, ok, c.want)
		}
	}
}

// TestWalkHops checks that the walk stops after maxHops entries, in one
// line or spread over many, at the address it reached.
func TestWalkHops(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	peer := netip.MustParseAddr("10.0.0.1")

	// Build 40 trusted hops left of the peer, with a client at the far left.
	hops := []string{"203.0.113.7"}
	for i := range 40 {
		hops = append(hops, fmt.Sprintf("10.1.0.%d", i+1))
	}

	// The walk reaches the 16th entry from the right and stops there.
	want := hops[len(hops)-maxHops]
	if got := Walk(peer, []string{strings.Join(hops, ", ")}, trusted); got.String() != want {
		t.Errorf("Walk(one line) = %s, want %s", got, want)
	}

	if got := Walk(peer, hops, trusted); got.String() != want {
		t.Errorf("Walk(many lines) = %s, want %s", got, want)
	}

	// A chain of exactly maxHops still reaches the client.
	short := hops[len(hops)-maxHops+1:]
	short = append([]string{"203.0.113.7"}, short...)
	if got := Walk(peer, short, trusted); got.String() != "203.0.113.7" {
		t.Errorf("Walk(%d hops) = %s, want the client", maxHops, got)
	}
}
