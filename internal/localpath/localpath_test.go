package localpath

import "testing"

func TestOK(t *testing.T) {
	for _, tc := range []struct {
		s    string
		want bool
	}{
		{"/", true},
		{"/users/1?tab=a", true},
		{"/a#frag", true},
		{"/search?q=100%", true},
		{"/a#100%", true},
		{"/caf%C3%A9", true},
		{"/a%20b", true},
		{"", false},
		{"users", false},
		{"//evil.example", false},
		{"/\\evil.example", false},
		{"https://evil.example", false},
		{"/a b", false},
		{"/a\tb", false},
		{"/caf\u00e9", false},
		{"/a\x7f", false},
		{"/%2Fevil.example", false},
		{"/%2F%2Fevil.example", false},
		{"/%5Cevil.example", false},
		{"/a%0Ab", false},
		{"/a%7Fb", false},
		{"/a%zz", false},
		{"%2Fa", false},
	} {
		if got := OK(tc.s); got != tc.want {
			t.Errorf("OK(%q) = %v, want %v", tc.s, got, tc.want)
		}
	}
}

func TestPrintable(t *testing.T) {
	for _, tc := range []struct {
		s    string
		want bool
	}{
		{"https://a.example/x?y=1", true},
		{"", true},
		{"a b", false},
		{"a\\b", false},
		{"a\x00", false},
		{"\u00e9", false},
	} {
		if got := Printable(tc.s); got != tc.want {
			t.Errorf("Printable(%q) = %v, want %v", tc.s, got, tc.want)
		}
	}
}
