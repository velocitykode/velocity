package web

import (
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// defaultPorts are the ports a serialized origin leaves out (URL standard,
// special schemes).
var defaultPorts = map[string]string{"ftp": "21", "http": "80", "https": "443", "ws": "80", "wss": "443"}

// forbidden reports whether r cannot be in a trusted host: a forbidden domain
// code point url.Parse lets through (URL standard, host representation), one
// outside ASCII, which a browser sends as punycode, or a comma, which a list
// from the environment splits on.
func forbidden(r rune) bool {
	return r >= 0x7f || strings.ContainsRune("<>[]%,", r)
}

// checkOrigin returns why o is not a serialized origin, the exact form a
// browser sends in Origin (HTML, ASCII serialization of an origin); only that
// form can match.
func checkOrigin(o string) error {
	// Take what the cross-origin check takes: scheme://host[:port].
	if err := http.NewCrossOriginProtection().AddTrustedOrigin(o); err != nil {
		return err
	}

	// The host is letters, digits, - and ., or an IPv6 address in brackets.
	u, _ := url.Parse(o)
	host := strings.ToLower(u.Hostname())
	if strings.HasPrefix(u.Host, "[") {
		addr, err := netip.ParseAddr(host)
		if err != nil || addr.Zone() != "" || addr.Is4In6() {
			return fmt.Errorf("invalid origin %q: host %q is not an IPv6 address", o, host)
		}

		// netip writes the short form the URL standard does (RFC 5952),
		// except for an IPv4 tail, refused above.
		host = "[" + addr.String() + "]"
	} else if strings.Contains(host, "*") {
		return fmt.Errorf("invalid origin %q: a * is not a wildcard; list each origin", o)
	} else if strings.ContainsFunc(host, forbidden) {
		return fmt.Errorf("invalid origin %q: host %q has a character a browser never sends or a list cannot hold", o, host)
	}

	// The port is a number up to 65535, left out when it is the default.
	scheme := strings.ToLower(u.Scheme)
	want := scheme + "://" + host
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n > 65535 {
			return fmt.Errorf("invalid origin %q: port %s is out of range", o, p)
		}

		if p = strconv.Itoa(n); p != defaultPorts[scheme] {
			want += ":" + p
		}
	}

	// Anything else, such as upper case or user info, can never match.
	if o != want {
		return fmt.Errorf("invalid origin %q: not a serialized origin; write %s", o, want)
	}

	return nil
}

// checkName returns why v cannot be a CORS method or header name: it must
// be a token (RFC 9110, section 5.6.2) other than *, which means any without
// credentials and only the name * with them (Fetch, 3.3.4).
func checkName(v string) error {
	if v == "*" || v == "" || strings.TrimLeft(v, "!#$%&'*+-.^_`|~0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz") != "" {
		return fmt.Errorf("%q is not a method or header name", v)
	}

	return nil
}

// checkMaxAge returns why d cannot be a preflight's max age: it must be zero
// or more, and whole seconds, as Access-Control-Max-Age is (Fetch, 3.3.4).
func checkMaxAge(d time.Duration) error {
	switch {
	case d < 0:
		return fmt.Errorf("max age %s is below zero", d)
	case d%time.Second != 0:
		return fmt.Errorf("max age %s is not whole seconds", d)
	}

	return nil
}
