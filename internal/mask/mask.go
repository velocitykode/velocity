// Package mask hides the secrets in a text: the user info and secret query
// values of its URLs, and its bearer tokens. The log and the errors a queue
// keeps share it.
package mask

import (
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Mark stands where a secret was.
const Mark = "[secret]"

const (
	// escaped is Mark as a URL holds it.
	escaped = "%5Bsecret%5D"
	// jsonAnd is & as encoding/json writes it.
	jsonAnd = `\u0026`
	// parseEnd follows the URL in an error of url.Parse.
	parseEnd = `": `
	// maxPassword is how far past a space or a quote the @ that ends a
	// password is looked for.
	maxPassword = 256
	// punctuation is what a text puts after a URL.
	punctuation = ".,:;)]}!"
)

// secretKeys are the keys, in snake case, whose values are secrets; a key
// that ends in _ and one of them is one too, such as client_secret or
// clientSecret.
var secretKeys = []string{"authorization", "cookie", "set_cookie", "password", "passwd", "token", "secret", "api_key", "apikey", "jwt", "private_key", "credentials", "session_id", "sessionid", "bearer", "sid"}

// Text returns s cut at n bytes, on a rune boundary, with the secrets in its
// URLs and its bearer tokens masked. A Mark can make it longer than n.
func Text(s string, n int) string {
	if len(s) <= n {
		return hide(s, 0, false)
	}

	// Cut, and mask whole a URL the cut runs through, since its secret
	// part may be what was cut short.
	s = strings.ToValidUTF8(s[:n], "")
	if loc := urlText.FindAllStringIndex(s, -1); len(loc) > 0 && loc[len(loc)-1][1] == len(s) {
		start := loc[len(loc)-1][0]
		s = s[:start] + s[start:start+strings.Index(s[start:], "://")+3] + Mark
	}

	return hide(s, 0, true)
}

// hide returns s with the secrets in its URLs and its bearer tokens masked,
// inside depth URLs. cut reports whether the end of s was cut off.
func hide(s string, depth int, cut bool) string {
	return hideBearer(hideKeys(hideURL(hideSpaced(hideUser(s, cut)), depth)))
}

// urlText finds the URLs in a text: a scheme, ://, then up to a space, a
// quote or an angle bracket.
var urlText = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// maxDepth is how many URLs inside URLs hideURL masks; one deeper is
// masked whole.
const maxDepth = 3

// hideURL returns s with the user info and secret query values of each URL
// in it masked, down to maxDepth URLs inside query values.
func hideURL(s string, depth int) string {
	if !strings.Contains(s, "://") {
		return s
	}

	if depth >= maxDepth {
		return Mark
	}

	// A match that runs into a second URL, as https://a/https://b, is cut
	// where the second scheme starts and each part masked.
	var mask func(raw string) string
	mask = func(raw string) string {
		// Only a second scheme in the authority or path starts another URL;
		// one in the query or fragment is maskURL's to handle.
		first := strings.Index(raw, "://") + 3
		k := strings.Index(raw[first:], "://")
		if q := strings.IndexAny(raw[first:], "?#"); k < 0 || q >= 0 && q < k {
			return maskURL(raw, depth)
		}

		start := first + k
		for start > first && schemeByte(raw[start-1]) {
			start--
		}

		return maskURL(raw[:start], depth) + mask(raw[start:])
	}

	// A whole value that is a URL is masked as one, quotes and all.
	if !strings.ContainsAny(s, " \t\r\n") {
		if u, err := url.Parse(s); err == nil && u.Scheme != "" && u.Host != "" {
			return mask(s)
		}
	}

	return urlText.ReplaceAllStringFunc(s, mask)
}

// schemeByte reports whether c may be in a URL scheme (RFC 3986, 3.1).
func schemeByte(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '+' || c == '-' || c == '.'
}

// maskURL returns raw with its user info and secret query values masked;
// one that does not parse keeps only its scheme, so nothing leaks.
func maskURL(raw string, depth int) string {
	// JSON writes the & of a query as \u0026.
	if before, _, ok := strings.Cut(raw, jsonAnd); ok && strings.ContainsAny(before, "?#") && !strings.Contains(raw, "&") {
		plain := strings.ReplaceAll(raw, jsonAnd, "&")
		if h := maskURL(plain, depth); h != plain {
			return strings.ReplaceAll(h, "&", jsonAnd)
		}
	}

	// A port with the punctuation of the text after it, such as :4000, or
	// :4000:, does not parse; the URL before that does.
	u, err := url.Parse(raw)
	if err != nil {
		head := strings.TrimRight(raw, punctuation)
		if _, err := url.Parse(head); err == nil {
			return maskURL(head, depth) + raw[len(head):]
		}

		return raw[:strings.Index(raw, "://")+3] + Mark
	}

	// Mask the user info, and each query value under a secret key; a query
	// that does not parse is masked whole.
	changed := false
	if u.User != nil {
		u.User, changed = url.User(Mark), true
	}

	if q, hid := maskQuery(u.RawQuery, depth); hid {
		u.RawQuery, changed = q, true
	}

	// A fragment of key=value pairs, as an OAuth redirect or a magic link
	// sends, is masked like a query, and one that holds a URL like a text.
	f, hid := u.Fragment, false
	if strings.Contains(f, "=") {
		f, hid = maskQuery(f, depth)
	}

	if !hid && strings.Contains(f, "://") {
		h := hide(f, depth+1, false)
		f, hid = h, h != f
	}

	if hid {
		u.Fragment, changed = f, true
	}

	if !changed {
		return raw
	}

	return u.String()
}

// maskQuery returns the query raw with the value of each secret key masked,
// and the secrets inside the other values, and reports whether it changed. A
// query that does not parse, or has a secret in a key, is masked whole.
func maskQuery(raw string, depth int) (string, bool) {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return Mark, true
	}

	changed := false
	for k, vs := range q {
		if strings.Contains(k, "://") && hide(k, depth+1, false) != k {
			return Mark, true
		}

		for i, v := range vs {
			h := Mark
			if !Key(k) {
				h = hide(v, depth+1, false)
			}

			if h != v {
				vs[i], changed = h, true
			}
		}
	}

	if !changed {
		return raw, false
	}

	return q.Encode(), true
}

// Key reports whether key names a secret: in snake case, or with
// every separator dropped, so APIkey and api-key match api_key too.
func Key(key string) bool {
	k := snake(key)
	bare := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(key))

	return slices.ContainsFunc(secretKeys, func(s string) bool {
		return k == s || strings.HasSuffix(k, "_"+s) || bare == strings.ReplaceAll(s, "_", "")
	})
}

// snake returns key in lower snake case: - becomes _, and an upper case
// letter after a lower case one or a digit starts a new word.
func snake(key string) string {
	var b strings.Builder
	rs := []rune(key)
	for i, r := range rs {
		w := r
		switch {
		case r == '-':
			w = '_'
		case unicode.IsUpper(r):
			// A word starts after a lower case letter or a digit, or at the
			// last capital of an acronym, as T in IDToken.
			prevLow := i > 0 && (unicode.IsLower(rs[i-1]) || unicode.IsDigit(rs[i-1]))
			acronymEnd := i > 0 && unicode.IsUpper(rs[i-1]) && i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if prevLow || acronymEnd {
				b.WriteByte('_')
			}

			w = unicode.ToLower(r)
		}

		b.WriteRune(w)
	}

	return b.String()
}

// bearerText finds a bearer token in a text (RFC 6750, section 2.1). One that
// ends in the word Bearer, as in Bearer Bearer x, goes on with the next word.
// The word can follow an escape, such as %3D for =.
var bearerText = regexp.MustCompile(`(?i)(\b|%[0-9a-f]{2})bearer(?:\s+[A-Za-z0-9._~+/=-]*\bbearer)*\s+[A-Za-z0-9._~+/=-]+`)

// anyScheme stands for the scheme of a URL that was masked with a token.
const anyScheme = "url"

// hideSpaced returns s with each bearer token in it masked. It goes before
// hideURL, since a URL ends at the space before the token. A token that runs
// into a URL leaves it a scheme, so hideURL finds the URL.
func hideSpaced(s string) string {
	if !strings.Contains(s, "://") || !strings.Contains(strings.ToLower(s), "bearer") {
		return s
	}

	var b strings.Builder
	done := 0
	for _, m := range bearerText.FindAllStringSubmatchIndex(s, -1) {
		b.WriteString(s[done:m[3]] + "Bearer " + Mark)
		done = m[1]
		if strings.HasPrefix(s[done:], "://") {
			b.WriteString(anyScheme)
		}
	}

	return b.String() + s[done:]
}

// hideBearer returns s with each bearer token in it masked.
func hideBearer(s string) string {
	if !strings.Contains(strings.ToLower(s), "bearer") {
		return s
	}

	return bearerText.ReplaceAllString(s, "${1}Bearer "+Mark)
}

// keyText finds the key of each key=value pair of a query or a fragment, also
// in a path without a scheme.
var keyText = regexp.MustCompile(`(?:[?&#;]|\\u0026)([A-Za-z0-9_.%\[\]-]{1,64})=`)

// bearerEnd is the word Bearer at the end of a value, and bearerNext the token
// or the Mark after it.
var (
	bearerEnd  = regexp.MustCompile(`(?i)(?:\b|%[0-9a-f]{2})bearer$`)
	bearerNext = regexp.MustCompile(`(?i)^(?:\s+[A-Za-z0-9._~+/=-]*\bbearer)*\s+([A-Za-z0-9._~+/=-]+|\[secret\])`)
)

// keyValues returns where the value of each secret key of a query in s is,
// but not of one that is masked, nor of one hideBearer masks.
func keyValues(s string) [][2]int {
	if !strings.Contains(s, "=") {
		return nil
	}

	var vals [][2]int
	done := 0
	for _, m := range keyText.FindAllStringSubmatchIndex(s, -1) {
		if m[0] < done || !Key(s[m[2]:m[3]]) {
			continue
		}

		// The value ends at the next pair, or where a URL does.
		val := s[m[1]:]
		if i := strings.IndexAny(val, " \t\r\n\"'<>&#"); i >= 0 {
			val = val[:i]
		}

		val, _, _ = strings.Cut(val, jsonAnd)
		end := m[1] + len(val)
		if val == "" || val == Mark || val == escaped {
			continue
		}

		// The word Bearer goes on with a token: hideBearer masks it, and what
		// stands before the word is masked with it.
		if at := bearerEnd.FindStringIndex(val); at != nil {
			next := bearerNext.FindString(s[end:])
			if at[0] == 0 && next != "" {
				continue
			}

			end += len(next)
		}

		vals = append(vals, [2]int{m[1], end})
		done = end
	}

	return vals
}

// hideKeys returns s with the value of each secret key of a query in it
// masked.
func hideKeys(s string) string {
	var b strings.Builder
	done := 0
	for _, v := range keyValues(s) {
		b.WriteString(s[done:v[0]] + escaped)
		done = v[1]
	}

	return b.String() + s[done:]
}

// blankKeys returns s with the value of each secret key of a query in it
// written over, so an @ in one does not end a user info.
func blankKeys(s string) string {
	if !strings.Contains(s, "@") {
		return s
	}

	vals := keyValues(s)
	if len(vals) == 0 {
		return s
	}

	b := []byte(s)
	for _, v := range vals {
		for i := v[0]; i < v[1]; i++ {
			b[i] = '_'
		}
	}

	return string(b)
}

// The parts of a URL hideUser looks at.
var (
	// hostText is a host with an optional port, or a list of them.
	hostText = regexp.MustCompile(`^[^:,]*(:\d{0,5})?(,[^:,]*(:\d{0,5})?)*$`)
	// pairText ends in a pair of a query whose value is not over.
	pairText = regexp.MustCompile(`[?&][^=&?#/@]+=[^&?#/]*$`)
	// tailText is what follows a password and not an email address: a host,
	// then a path, a query or a port.
	tailText = regexp.MustCompile(`^@[\w.,:\[\]-]*([/?]|:\d)`)
)

// hideUser returns s with the user info masked in each URL whose password
// holds a character that must be escaped there, such as / or a space, since
// url.Parse finds no user info in it. In doubt it masks more of the URL. cut
// reports whether the end of s was cut off.
func hideUser(s string, cut bool) string {
	if !strings.Contains(s, "://") {
		return s
	}

	var b strings.Builder
	done := 0
	for i := 0; ; {
		// Find the next scheme.
		k := strings.Index(s[i:], "://")
		if k < 0 {
			break
		}

		from := i + k + 3
		scheme := schemeAt(s, i+k)
		i = from
		if scheme == from-3 {
			continue
		}

		// url.Parse quotes the whole URL, and pieces of it, in its error.
		quoted := strings.HasSuffix(s[:scheme], `parse "`)
		if quoted && (cut || strings.Contains(s[from:], parseEnd)) {
			end, piece, pieceEnd := parseError(s, from)
			if end > from {
				b.WriteString(s[done:from] + hidden(s, end))
				done, i = end, end
			}

			if piece > 0 {
				b.WriteString(s[done:piece] + Mark)
				done, i = pieceEnd, pieceEnd
			}

			continue
		}

		if end := userEnd(s, s[scheme:from-3], from, cut); end > from {
			b.WriteString(s[done:from] + hidden(s, end))
			done, i = end, end
		}
	}

	if done == 0 {
		return s
	}

	// What follows a hidden user info can lack the ? of its query, and then
	// url.Parse would end the user info at an @ in a secret value.
	return hideKeys(b.String() + s[done:])
}

// schemeAt returns where the scheme that ends at i starts in s.
func schemeAt(s string, i int) int {
	for i > 0 && schemeByte(s[i-1]) {
		i--
	}

	return i
}

// hidden returns what stands for a user info that ends at end in s: before
// an @, a user info again.
func hidden(s string, end int) string {
	if end < len(s) {
		return escaped
	}

	return Mark
}

// parseError reads an error of url.Parse, whose URL goes on at from in s. It
// returns where the user info ends, or 0 for none, and the place of a piece
// of the URL that the reason quotes, or 0 for none to mask.
func parseError(s string, from int) (end, piece, pieceEnd int) {
	// Find the end of the URL; without one, it was cut off.
	n := strings.Index(s[from:], parseEnd)
	if n < 0 {
		return len(s), 0, 0
	}

	at := strings.LastIndexByte(blankKeys(s[from:from+n]), '@')
	if at >= 0 {
		end = from + at
	}

	// A bad port is most often a password; a bad escape can be part of one.
	reason := s[from+n+len(parseEnd):]
	for _, r := range []string{`invalid port "`, `invalid URL escape "`} {
		if !strings.HasPrefix(reason, r) || at < 0 && r != `invalid port "` {
			continue
		}

		piece = from + n + len(parseEnd) + len(r)
		pieceEnd = len(s)
		if q := strings.IndexByte(s[piece:], '"'); q >= 0 {
			pieceEnd = piece + q
		}
	}

	return end, piece, pieceEnd
}

// userEnd returns where the user info of the URL that goes on at from in s
// ends: at its @, or at the end of s when the @ was cut off. It returns 0
// for a URL without one, or with one that url.Parse finds.
func userEnd(s, scheme string, from int, cut bool) int {
	// Look up to the next URL or the end of the line.
	line := s[from:]
	if i := strings.Index(line, "://"); i >= 0 {
		line, cut = line[:schemeAt(line, i)], false
	}

	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line, cut = line[:i], false
	}

	// Read the host and port, as url.Parse does.
	raw := line
	if i := strings.IndexAny(line, " \t\"'<>"); i >= 0 {
		raw = line[:i]
	}

	host, rest := raw, ""
	if i := strings.IndexAny(raw, "/?#"); i >= 0 {
		host, rest = raw[:i], raw[i:]
	} else {
		host = strings.TrimRight(raw, strings.ReplaceAll(punctuation, ":", ""))
	}

	name, port, ok := strings.Cut(host, ":")
	if !ok || strings.Contains(host, "@") || strings.HasPrefix(host, "[") {
		return 0
	}

	// A port that is none is a password: it goes on to the @. One in the
	// value of a secret key is part of that.
	line = blankKeys(line)
	raw = line[:len(raw)]
	at := strings.LastIndexByte(raw, '@')
	port = strings.TrimRight(port, ":")
	switch {
	case !hostText.MatchString(name + ":" + port), port == "" && rest != "":
		if at < 0 {
			at = passwordEnd(line, len(raw), cut)
		}

	// A path or a query with an @ in it, unless the host is one for sure.
	case at >= 0:
		if realHost(scheme, name, rest, raw[:at]) {
			return 0
		}

	// A port or a colon, then a space or a quote: a password when the next
	// word ends like a URL.
	case len(raw) < len(line):
		word := line[len(raw)+1:]
		if i := strings.IndexAny(word, " \t"); i >= 0 {
			word = word[:i]
		} else if cut && word != "" && !realHost(scheme, name, "", "") {
			return len(s)
		}

		i := strings.LastIndexByte(word, '@')
		if i < 0 || !tailText.MatchString(word[i:]) || realHost(scheme, name, "", "") {
			return 0
		}

		at = len(raw) + 1 + i
	}

	if at < 0 {
		return 0
	}

	return from + at
}

// passwordEnd returns where the @ after a password is in line, which goes on
// at from, or -1.
func passwordEnd(line string, from int, cut bool) int {
	rest := line[from:]
	if len(rest) > maxPassword {
		rest, cut = rest[:maxPassword], false
	}

	i := strings.IndexByte(rest, '@')
	switch {
	case i < 0 && cut:
		return len(line)
	case i < 0:
		return -1
	}

	// A password can hold an @ too: take the last one of the word.
	word := rest[i:]
	if j := strings.IndexAny(word, " \t\"'<>"); j >= 0 {
		word = word[:j]
	}

	return from + i + strings.LastIndexByte(word, '@')
}

// realHost reports whether name, before a port, is a host and no user name:
// this machine, an address, a name before a path or a query of http or https,
// or on the web a name with a dot, one before an @ that starts the path, or
// one before a pair of a query, which before holds.
func realHost(scheme, name, rest, before string) bool {
	if _, err := netip.ParseAddr(name); err == nil || strings.EqualFold(name, "localhost") {
		return true
	}

	// A one-word host with a port is usual on the web, as inside Docker.
	scheme = strings.ToLower(scheme)
	if (scheme == "http" || scheme == "https") && rest != "" && rest[0] != '#' {
		return true
	}

	switch scheme {
	case "http", "https", "ws", "wss":
		return name == "" || strings.Contains(name, ".") || strings.HasPrefix(rest, "/@") || pairText.MatchString(before)
	}

	return false
}
