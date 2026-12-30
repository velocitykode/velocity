// Package httphead holds header rules the web packages share.
package httphead

import (
	"net/http"
	"strings"
)

// AddVary adds name to h's Vary, unless a Vary value already names it or *.
// Tokens match without regard to case, after trimming optional white space,
// space and tab only (RFC 9110, sections 5.6.3 and 12.5.5).
func AddVary(h http.Header, name string) {
	for _, v := range h["Vary"] {
		for part := range strings.SplitSeq(v, ",") {
			if p := strings.Trim(part, " \t"); p == "*" || strings.EqualFold(p, name) {
				return
			}
		}
	}

	h.Add("Vary", name)
}

// Bearer returns the token of h's Authorization header: "Bearer", in any
// case, then one or more spaces and the token (RFC 6750, section 2.1; RFC
// 9110, section 11.1). sent reports whether h has an Authorization header;
// ok reports whether it has exactly one, with the Bearer scheme.
func Bearer(h http.Header) (token string, sent, ok bool) {
	// Take exactly one Authorization header.
	values := h.Values("Authorization")
	if len(values) != 1 {
		return "", len(values) > 0, false
	}

	// Take the token after the scheme and its spaces.
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", true, false
	}

	return strings.TrimLeft(token, " "), true, true
}

// Param is one auth-param of a challenge (RFC 9110, section 11.2).
type Param struct {
	// Name is the param's name, lower case; Value its value, unquoted.
	Name, Value string
	// Raw is the param as sent, name=value with the value's quotes.
	Raw string
}

// Params returns the auth-params of s, a challenge's text after its scheme:
// name=token or name=quoted-string, split on commas outside quotes, white
// space around each ignored. ok is false when s is not such a list.
func Params(s string) (params []Param, ok bool) {
	for i := 0; ; {
		// Skip white space and empty list elements.
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == ',') {
			i++
		}

		if i == len(s) {
			return params, true
		}

		// Read the name, then "=" with optional white space around it.
		start := i
		for i < len(s) && tchar(s[i]) {
			i++
		}

		name := s[start:i]
		i = skipSpace(s, i)
		if name == "" || i == len(s) || s[i] != '=' {
			return nil, false
		}

		i = skipSpace(s, i+1)

		// Read the value: a quoted string, its escapes undone, or a token.
		var value string
		switch {
		case i < len(s) && s[i] == '"':
			var b strings.Builder
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}

				b.WriteByte(s[i])
			}

			if i == len(s) {
				return nil, false
			}

			i++
			value = b.String()
		default:
			vs := i
			for i < len(s) && tchar(s[i]) {
				i++
			}

			if value = s[vs:i]; value == "" {
				return nil, false
			}
		}

		params = append(params, Param{Name: strings.ToLower(name), Value: value, Raw: name + "=" + rawValue(s, start, i)})

		// The next param follows a comma.
		if i = skipSpace(s, i); i < len(s) && s[i] != ',' {
			return nil, false
		}
	}
}

// rawValue returns the value part of the param that runs from start to end
// in s, as sent.
func rawValue(s string, start, end int) string {
	_, v, _ := strings.Cut(s[start:end], "=")

	return strings.TrimLeft(v, " \t")
}

// skipSpace returns the index of the first byte at or after i that is not
// a space or tab.
func skipSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}

	return i
}

// Token reports whether s is a token, such as a header's name (RFC 9110,
// 5.6.2).
func Token(s string) bool {
	for i := range len(s) {
		if !tchar(s[i]) {
			return false
		}
	}

	return s != ""
}

// tchar reports whether c may appear in a token (RFC 9110, section 5.6.2).
func tchar(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}

	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}
