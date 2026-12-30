package httphead

import (
	"net/http"
	"slices"
	"testing"
)

func TestAddVary(t *testing.T) {
	for _, tc := range []struct {
		name string
		vary []string
		want []string
	}{
		{"none", nil, []string{"Cookie"}},
		{"other", []string{"Accept"}, []string{"Accept", "Cookie"}},
		{"there", []string{"Cookie"}, []string{"Cookie"}},
		{"any case in a list", []string{"Accept, cookie"}, []string{"Accept, cookie"}},
		{"after a tab", []string{"Accept,\tCookie"}, []string{"Accept,\tCookie"}},
		{"after a no-break space", []string{"Accept,\u00a0Cookie"}, []string{"Accept,\u00a0Cookie", "Cookie"}},
		{"star", []string{"*"}, []string{"*"}},
		{"star in a list", []string{"Accept, *"}, []string{"Accept, *"}},
		{"later value", []string{"Accept", "Cookie"}, []string{"Accept", "Cookie"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			if tc.vary != nil {
				h["Vary"] = slices.Clone(tc.vary)
			}

			AddVary(h, "Cookie")
			if got := h["Vary"]; !slices.Equal(got, tc.want) {
				t.Fatalf("Vary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBearer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		values   []string
		token    string
		sent, ok bool
	}{
		{"none", nil, "", false, false},
		{"bearer", []string{"Bearer abc"}, "abc", true, true},
		{"any case, extra spaces", []string{"bEaReR   abc"}, "abc", true, true},
		{"empty token", []string{"Bearer "}, "", true, true},
		{"two headers", []string{"Bearer abc", "Bearer abc"}, "", true, false},
		{"no space", []string{"Bearerabc"}, "", true, false},
		{"other scheme", []string{"Basic abc"}, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for _, v := range tc.values {
				h.Add("Authorization", v)
			}

			token, sent, ok := Bearer(h)
			if token != tc.token || sent != tc.sent || ok != tc.ok {
				t.Errorf("Bearer = %q, %v, %v; want %q, %v, %v", token, sent, ok, tc.token, tc.sent, tc.ok)
			}
		})
	}
}

func TestParams(t *testing.T) {
	type p = Param
	for _, tc := range []struct {
		in   string
		want []Param
		ok   bool
	}{
		{"", nil, true},
		{" , ,", nil, true},
		{`realm="a, b"`, []p{{"realm", "a, b", `realm="a, b"`}}, true},
		{`Error = "x" ,scope=read`, []p{{"error", "x", `Error="x"`}, {"scope", "read", "scope=read"}}, true},
		{"\tA=b\t,\tc=\"d\\\"e\"", []p{{"a", "b", "A=b"}, {"c", `d"e`, `c="d\"e"`}}, true},
		{`a="\\"`, []p{{"a", `\`, `a="\\"`}}, true},
		{`a="x`, nil, false},
		{`a="x\`, nil, false},
		{"a", nil, false},
		{"=b", nil, false},
		{"a=", nil, false},
		{"a=b c=d", nil, false},
		{"abc==", nil, false},
		{"a=b,", []p{{"a", "b", "a=b"}}, true},
	} {
		got, ok := Params(tc.in)
		if ok != tc.ok || !slices.Equal(got, tc.want) {
			t.Errorf("Params(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// TestToken checks what a token may hold.
func TestToken(t *testing.T) {
	for s, want := range map[string]bool{"channels.v2": true, "X-Team": true, "!#$%&'*+-.^_`|~09azAZ": true, "": false, "a b": false, "a,b": false, "a\r\n": false, "é": false, "a/b": false} {
		if got := Token(s); got != want {
			t.Errorf("Token(%q) = %v", s, got)
		}
	}
}
