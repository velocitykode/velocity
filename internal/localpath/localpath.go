// Package localpath says whether a redirect target is a path on this site.
package localpath

import (
	"net/url"
	"strings"
)

// OK reports whether s is a path on this site, safe as a Location: it starts
// with one /, is Printable, and its path, percent-decoded, still starts with
// one / and holds no control byte or backslash. The query and fragment are
// checked only as written, so a value such as q=100% is kept.
func OK(s string) bool {
	// Check s as written: "//host" and "/\host" are other sites to a browser.
	if !rooted(s) || !Printable(s) {
		return false
	}

	// Check the path again after percent-decoding.
	path := s
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		path = s[:i]
	}

	d, err := url.PathUnescape(path)
	if err != nil || !rooted(d) {
		return false
	}

	for _, c := range []byte(d) {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}

	return true
}

// Printable reports whether s is printable ASCII without a space or a
// backslash. A URL in a header is ASCII; other bytes must be percent-encoded.
func Printable(s string) bool {
	for _, c := range []byte(s) {
		if c <= ' ' || c >= 0x7f || c == '\\' {
			return false
		}
	}

	return true
}

// rooted reports whether p starts with one /.
func rooted(p string) bool {
	return p != "" && p[0] == '/' && (len(p) == 1 || p[1] != '/')
}
