// Package clientaddr reads the client address from X-Forwarded-For behind
// trusted proxies, and carries the address web resolved in a request's
// context, for ratelimit.ClientIP.
package clientaddr

import (
	"context"
	"net/netip"
	"slices"
	"strings"
)

// maxHops caps the X-Forwarded-For entries one walk reads, so the work per
// request stays bounded whatever the header holds.
const maxHops = 16

// key is the context key of the resolved address.
type key struct{}

// With returns ctx carrying a, the client address web resolved.
func With(ctx context.Context, a netip.Addr) context.Context {
	return context.WithValue(ctx, key{}, a)
}

// From returns the address With put in ctx, and false when there is none.
func From(ctx context.Context) (netip.Addr, bool) {
	a, ok := ctx.Value(key{}).(netip.Addr)

	return a, ok
}

// Walk walks the X-Forwarded-For lines xff from the right while the address
// reached is in trusted, starting at peer, and returns the first address not
// in trusted, else the last it reached. An entry that is not an address
// stops the walk at the proxy before it. It reads at most 16 entries.
func Walk(peer netip.Addr, xff []string, trusted []netip.Prefix) netip.Addr {
	addr := peer
	hops := 0
	for _, line := range slices.Backward(xff) {
		for line != "" && hops < maxHops && Trusted(trusted, addr) {
			hops++
			var hop string
			if j := strings.LastIndexByte(line, ','); j >= 0 {
				line, hop = line[:j], line[j+1:]
			} else {
				line, hop = "", line
			}

			a, ok := Parse(hop)
			if !ok {
				return addr
			}

			addr = a
		}
	}

	return addr
}

// Parse parses a peer or an X-Forwarded-For entry: an address, with or
// without a port, and an IPv6 address with or without brackets. It returns
// the address without an IPv6 zone, and an IPv4-mapped IPv6 address as IPv4,
// so prefixes match it.
func Parse(s string) (netip.Addr, bool) {
	// Try the form s looks like first, since a failed parse allocates its
	// error: one colon or a bracket means a port.
	s = strings.TrimSpace(s)
	if strings.Count(s, ":") == 1 || strings.HasPrefix(s, "[") {
		if ap, err := netip.ParseAddrPort(s); err == nil {
			return plain(ap.Addr()), true
		}
	}

	if a, err := netip.ParseAddr(s); err == nil {
		return plain(a), true
	}

	if v6, ok := strings.CutPrefix(s, "["); ok {
		if v6, ok = strings.CutSuffix(v6, "]"); ok {
			a, err := netip.ParseAddr(v6)
			return plain(a), err == nil && a.Is6()
		}
	}

	return netip.Addr{}, false
}

// Trusted reports whether some prefix in ps contains a.
func Trusted(ps []netip.Prefix, a netip.Addr) bool {
	return slices.ContainsFunc(ps, func(p netip.Prefix) bool { return p.Contains(a) })
}

// plain returns a without an IPv6 zone, and an IPv4-mapped IPv6 address as
// IPv4.
func plain(a netip.Addr) netip.Addr { return a.WithZone("").Unmap() }
