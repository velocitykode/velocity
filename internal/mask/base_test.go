package mask

import (
	"maps"
	"math/rand/v2"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The base rules are the least Text must do: url.Parse finds the parts of a
// URL, and a bearer token is masked last. They stay as they are when Text
// changes.
var (
	baseURL    = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)
	baseBearer = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]+`)
)

// baseText is Text by the base rules.
func baseText(s string, n int) string {
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "")
		if loc := baseURL.FindAllStringIndex(s, -1); len(loc) > 0 && loc[len(loc)-1][1] == len(s) {
			start := loc[len(loc)-1][0]
			s = s[:start+strings.Index(s[start:], "://")+3] + Mark
		}
	}

	return baseBearer.ReplaceAllString(baseHideURL(s, 0), "Bearer "+Mark)
}

// baseHideURL is hideURL by the base rules.
func baseHideURL(s string, depth int) string {
	if !strings.Contains(s, "://") {
		return s
	}

	if depth >= 3 {
		return Mark
	}

	// Mask each part of a URL that runs into a second one.
	var mask func(raw string) string
	mask = func(raw string) string {
		first := strings.Index(raw, "://") + 3
		k := strings.Index(raw[first:], "://")
		if q := strings.IndexAny(raw[first:], "?#"); k < 0 || q >= 0 && q < k {
			return baseMaskURL(raw, depth)
		}

		start := first + k
		for start > first && schemeByte(raw[start-1]) {
			start--
		}

		return baseMaskURL(raw[:start], depth) + mask(raw[start:])
	}

	// A whole value that is a URL is masked as one.
	if !strings.ContainsAny(s, " \t\r\n") {
		if u, err := url.Parse(s); err == nil && u.Scheme != "" && u.Host != "" {
			return mask(s)
		}
	}

	return baseURL.ReplaceAllStringFunc(s, mask)
}

// baseMaskURL is maskURL by the base rules.
func baseMaskURL(raw string, depth int) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw[:strings.Index(raw, "://")+3] + Mark
	}

	// Mask the user info.
	changed := u.User != nil
	if changed {
		u.User = url.User(Mark)
	}

	// Mask the secret values of the query, and the URLs in the others.
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		u.RawQuery, changed = Mark, true
	}

	hid := false
	for k, vs := range q {
		for i, v := range vs {
			h := Mark
			if !Key(k) {
				h = baseHideURL(v, depth+1)
			}

			if h != v {
				vs[i], hid = h, true
			}
		}
	}

	if err == nil && hid {
		u.RawQuery, changed = q.Encode(), true
	}

	// Mask the secret values of the fragment.
	if strings.Contains(u.Fragment, "=") {
		f, err := url.ParseQuery(u.Fragment)
		switch {
		case err != nil:
			u.Fragment, changed = Mark, true
		case slices.ContainsFunc(slices.Collect(maps.Keys(f)), Key):
			for k := range f {
				if Key(k) {
					f.Set(k, Mark)
				}
			}

			u.Fragment, changed = f.Encode(), true
		}
	}

	if !changed {
		return raw
	}

	return u.String()
}

// basePieces are what FuzzBase puts together; each HUSH is a secret.
var basePieces = []string{
	"?token=HUSH", "&token=HUSH", "?token=Bearer HUSH", "&authorization=bearer HUSH", "#token=Bearer HUSH", "Bearer HUSH", "Bearer Bearer HUSH", "https://u:HUSH@h/", "postgres://u:HUSH@h/db", "redis://:HUSH@h", "?password=ab@HUSH", "&password=ab@HUSH",
	"https://h/", "https://i/?", "wss://h/ws", "http://web:8080/", "postgres://db:5432/app", "postgres://", "://", "redis://u:/p@h/",
	"?", "&", "#", "/", "=", ":", "@", ";", ",", ".", " ", "\n", "\t", `"`, "'", "<", ">", "%20", "%2F", "%3F", `\u0026`,
	"next=", "?next=", "#next=", "#/r?a=1&", "/cb?", "a=1&", "page=2", "Bearer ", "bearer", "h", "12", "[::1]", `parse "`, `": `, "é",
}

// hostSecret is a secret that stands where a host name does.
var hostSecret = regexp.MustCompile(`(secret\]|%5Bsecret%5D)@HUSH`)

// showsMore reports whether got, the Text of s cut at n, shows a secret that
// the base rules hide.
func showsMore(s string, n int, got string) bool {
	if !shows(hostSecret.ReplaceAllString(got, "")) || shows(baseText(s, n)) {
		return false
	}

	// The base rules take \u0026 for a part of the value before it, and so
	// hide what is no secret after an &.
	plain := strings.ReplaceAll(s[:n], jsonAnd, "&")

	return plain == s[:n] || !shows(baseText(plain, len(plain)))
}

// shows reports whether s holds a part of a secret; url.Parse writes a scheme
// in lower case.
func shows(s string) bool {
	return strings.Contains(strings.ToLower(s), "hu")
}

// FuzzBase checks that Text hides each secret the base rules hide.
func FuzzBase(f *testing.F) {
	for seed := range uint64(200) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, seed uint64) {
		r := rand.New(rand.NewPCG(seed, 1))
		for range 200 {
			var b strings.Builder
			for range 1 + r.IntN(8) {
				b.WriteString(basePieces[r.IntN(len(basePieces))])
			}

			// Cut one text in three.
			s := b.String()
			n := len(s)
			if r.IntN(3) == 0 {
				n = r.IntN(len(s) + 1)
			}

			if got := Text(s, n); showsMore(s, n, got) {
				t.Errorf("Text(%q, %d) = %q, the base rules give %q", s, n, got, baseText(s, n))
			}
		}
	})
}
