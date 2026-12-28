package log_test

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestRedactKeys checks that a value under a key that names a secret, and
// the secret headers of an http.Header, are written as [secret], in both
// formats.
func TestRedactKeys(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		var out bytes.Buffer
		l := logger(t, &out, format, "info")
		h := http.Header{"Authorization": {"Bearer tok"}, "Cookie": {"s=1"}, "Accept": {"text/html"}}
		l.Info(t.Context(), "m", "Authorization", "Bearer tok", "password", "hunter2", "api_key", "k1", "Set-Cookie", "s=2", "x_token", "t1", "client_secret", "c1", "header", h, "user", "ada")
		got := out.String()
		for _, leak := range []string{"Bearer tok", "hunter2", "k1", "s=1", "s=2", "t1", "c1"} {
			if strings.Contains(got, leak) {
				t.Errorf("%s: line leaks %q: %s", format, leak, got)
			}
		}

		if !strings.Contains(got, "ada") || !strings.Contains(got, "text/html") || !strings.Contains(got, "[secret]") {
			t.Errorf("%s: line = %s", format, got)
		}
	}
}

// TestValueCap checks that a string value over 8 KiB is cut, and a line
// over 64 KiB too.
func TestValueCap(t *testing.T) {
	var out bytes.Buffer
	l := logger(t, &out, "json", "info")
	l.Info(t.Context(), "m", "big", strings.Repeat("a", 10<<10))
	if n := strings.Count(out.String(), "a"); n > 8<<10+16 || !strings.Contains(out.String(), "(cut)") {
		t.Errorf("value kept %d bytes", n)
	}

	out.Reset()
	var args []any
	for i := range 20 {
		args = append(args, "k"+strings.Repeat("x", i), strings.Repeat("b", 8<<10))
	}

	l.Info(t.Context(), "m", args...)
	if n := out.Len(); n > 64<<10 || !strings.HasSuffix(out.String(), "\n") {
		t.Errorf("line is %d bytes", n)
	}
}

// TestControlChars checks that a value cannot break the line or turn text
// around: newlines, ESC and U+202E come out escaped.
func TestControlChars(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		var out bytes.Buffer
		l := logger(t, &out, format, "info")
		l.Info(t.Context(), "m", "v", "a\nlevel=ERROR msg=forged\x1b[31m\u202eexe.pdf")
		got := out.String()
		if strings.Count(got, "\n") != 1 || strings.ContainsAny(got, "\x1b\u202e") || !strings.Contains(got, "u202e") {
			t.Errorf("%s: line = %q", format, got)
		}
	}
}

// TestRedactMore checks the shapes a secret also takes: camelCase keys,
// jwt, private_key and passwd, a plain map of headers, a URL with user info
// or a secret query value, and a logged request, in both formats.
func TestRedactMore(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		var out bytes.Buffer
		l := logger(t, &out, format, "info")
		req, _ := http.NewRequest(http.MethodGet, "https://shop.example/orders?token=q1", nil)
		req.Header.Set("Authorization", "Bearer r1")
		l.Info(t.Context(), "m",
			"accessToken", "a1", "refreshToken", "a2", "clientSecret", "a3", "jwt", "a4", "private_key", "a5", "passwd", "a6",
			"headers", map[string][]string{"Authorization": {"Bearer m1"}, "Accept": {"text/html"}},
			"hook", "https://admin:u1@hooks.example/p?token=u2&page=2",
			"req", req, "nilreq", (*http.Request)(nil), "APIKey", "a7",
			"odd", "x://[bad", "relative", "see a://b", "plain", "https://shop.example/a?page=3",
			"IDToken", "a8", "CSRFToken", "a9", "AWSSecret", "b1",
			"err", &url.Error{Op: "Get", URL: "https://bob:u3@api.example/x?api_key=u4", Err: errors.New("refused")},
			"note", "calling https://carl:u5@api.example/y then stopping",
			"badq", "https://api.example/z?token=%zz&x=u6",
			"hdrs", map[string][]string{"X-Auth-Token": {"m2"}},
			"user", "ada")
		got := out.String()
		for _, leak := range []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8", "a9", "b1", "m1", "m2", "u1", "u2", "u3", "u4", "u5", "u6", "q1", "r1"} {
			if strings.Contains(got, `"`+leak) || strings.Contains(got, "="+leak) || strings.Contains(got, " "+leak) || strings.Contains(got, ":"+leak) {
				t.Errorf("%s: line leaks %q: %s", format, leak, got)
			}
		}

		for _, keep := range []string{"ada", "text/html", "hooks.example", "page=2", "GET", "/orders", "<nil>", "x://[secret]", "page=3", "api.example", "then stopping", "refused"} {
			if !strings.Contains(got, keep) {
				t.Errorf("%s: line lacks %q: %s", format, keep, got)
			}
		}
	}
}

// name is a named string type, as an app's own types often are.
type name string

// TestRedactShapes checks values that are not plain strings: a named string
// type is escaped and cut, maps are masked by key, and URLs inside a whole
// value or a query value are masked.
func TestRedactShapes(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		var out bytes.Buffer
		l := logger(t, &out, format, "info")
		l.Info(t.Context(), "m",
			"n", name("x\u202ey"+strings.Repeat("z", 9<<10)),
			"ms", map[string]string{"Authorization": "x1", "page": "2"},
			"ma", map[string]any{"password": "x2", "hook": "https://u:x3@h.example/p"},
			"APIkey", "x4",
			"quoted", "https://us'er:x5@h.example/p",
			"nested", "https://h.example/?next=https://u:x6@b.example/c")
		got := out.String()
		for _, leak := range []string{"x1", "x2", "x3", "x4", "x5", "x6", "\u202e"} {
			if strings.Contains(got, leak) {
				t.Errorf("%s: line leaks %q: %s", format, leak, got)
			}
		}

		if !strings.Contains(got, "u202e") || !strings.Contains(got, "(cut)") || strings.Count(got, "z") > 8<<10 {
			t.Errorf("%s: named string not escaped and cut", format)
		}
	}
}

// TestRedactNested checks URLs in slices, URLs that run into each other,
// every value of a repeated query key, and a nesting past the depth.
func TestRedactNested(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		var out bytes.Buffer
		l := logger(t, &out, format, "info")
		deep := "https://a.example/?n=" + url.QueryEscape("https://b.example/?n="+url.QueryEscape("https://c.example/?n="+url.QueryEscape("https://u:y5@d.example/")))
		l.Info(t.Context(), "m",
			"list", []string{"https://u:y1@h.example/"},
			"any", []any{map[string]any{"token": "y2"}, "https://u:y3@g.example/"},
			"run", "https://h.example/https://u:y4@g.example/",
			"repeat", "https://h.example/?next=https://a.example/&next=https://u:y6@b.example/",
			"deep", deep)
		got := out.String()
		for _, leak := range []string{"y1", "y2", "y3", "y4", "y5", "y6"} {
			if strings.Contains(got, leak) {
				t.Errorf("%s: line leaks %q: %s", format, leak, got)
			}
		}
	}
}

// TestRedactQueryURLs checks that a URL in a query value is not taken for a
// run-on URL, so the keys after it are still masked, and that a URL the
// 8 KiB cut runs through is masked whole.
func TestRedactQueryURLs(t *testing.T) {
	var out bytes.Buffer
	l := logger(t, &out, "json", "info")
	l.Info(t.Context(), "m",
		"a", "https://h.example/?next=https://a.example/&token=z1",
		"b", "https://h.example/?secret=https://h.example/z2",
		"c", "https://h.example/x'https://u:z3@g.example/",
		"d", strings.Repeat("w", 8<<10-24)+" https://ada:z4z4z4z4z4z4@h.example/")
	got := out.String()
	for _, leak := range []string{"z1", "z2", "z3", "ada", "z4"} {
		if strings.Contains(got, leak) {
			t.Errorf("line leaks %q: %s", leak, got)
		}
	}
}

// TestRedactGroups checks that the pairs of a group named like a secret,
// and a credentials key, are masked.
func TestRedactGroups(t *testing.T) {
	var out bytes.Buffer
	l := logger(t, &out, "json", "info")
	l.Info(t.Context(), "m", slog.Group("token", "value", "g1", "kind", "g2"), "credentials", "g3", "user", "ada")
	got := out.String()
	for _, leak := range []string{"g1", "g2", "g3"} {
		if strings.Contains(got, leak) {
			t.Errorf("line leaks %q: %s", leak, got)
		}
	}

	if !strings.Contains(got, "ada") {
		t.Errorf("line = %s", got)
	}
}

// TestRedactRound2 checks session ids, bearer, url.URL and url.Values
// values, and secret keys in a URL fragment.
func TestRedactRound2(t *testing.T) {
	u, _ := url.Parse("https://ada:k1@h.example/p?token=k2")
	for _, format := range []string{"text", "json"} {
		var out bytes.Buffer
		l := logger(t, &out, format, "info")
		l.Info(t.Context(), "m",
			"session_id", "k3", "sessionid", "k4", "X-Session-Id", "k5", "bearer", "k6",
			"u", u, "uv", *u,
			"form", url.Values{"password": {"k7"}, "email": {"ada@example.com"}},
			"magic", "https://h.example/cb#access_token=k8&state=s1",
			"nilu", (*url.URL)(nil), "badfrag", "https://h.example/#a=%25zz&token=k9")
		got := out.String()
		for _, leak := range []string{"k1", "k2", "k3", "k4", "k5", "k6", "k7", "k8", "k9"} {
			if strings.Contains(got, leak) {
				t.Errorf("%s: line leaks %q: %s", format, leak, got)
			}
		}

		for _, keep := range []string{"ada@example.com", "state=s1", "h.example"} {
			if !strings.Contains(got, keep) {
				t.Errorf("%s: line lacks %q: %s", format, keep, got)
			}
		}
	}
}

// TestRedactBearer checks that a bearer token is masked wherever it sits,
// under any key or inside free text and errors, and that sid is a secret
// key.
func TestRedactBearer(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		var out bytes.Buffer
		l := logger(t, &out, format, "info")
		l.Info(t.Context(), "m", "hdr", "Bearer b1.b1", "note", "sent bearer b2-b2 to the api", "err", errors.New("refused: BEARER b3"), "sid", "b4", "user", "ada")
		got := out.String()
		for _, leak := range []string{"b1", "b2", "b3", "b4"} {
			if strings.Contains(got, leak) {
				t.Errorf("%s: line leaks %q: %s", format, leak, got)
			}
		}

		if !strings.Contains(got, "to the api") || !strings.Contains(got, "ada") {
			t.Errorf("%s: line = %s", format, got)
		}
	}
}
