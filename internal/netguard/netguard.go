// Package netguard says whether an address is public: the one list of
// blocked ranges behind the httpclient dial guard and internal/hostclient.
package netguard

import (
	"net/netip"
	"slices"
)

// blocked are the ranges the guard refuses: every block the IANA special
// purpose registries mark Globally Reachable False, and multicast. A few
// reachable anycast blocks inside 192.0.0.0/24, 2001::/23 and 64:ff9b:1::/48
// are refused with them.
var blocked = prefixes(
	// IPv4 (iana.org/assignments/iana-ipv4-special-registry).
	"0.0.0.0/8",       // this network, 0.0.0.0/32 included
	"10.0.0.0/8",      // private use
	"100.64.0.0/10",   // shared address space
	"127.0.0.0/8",     // loopback
	"169.254.0.0/16",  // link local, the AWS metadata address included
	"172.16.0.0/12",   // private use
	"192.0.0.0/24",    // IETF protocol assignments, 192.0.0.0/29, .8 and .170/31 included
	"192.0.2.0/24",    // documentation (TEST-NET-1)
	"192.88.99.0/24",  // deprecated 6to4 relay anycast, 6a44 relay 192.88.99.2 included
	"192.168.0.0/16",  // private use
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // documentation (TEST-NET-2)
	"203.0.113.0/24",  // documentation (TEST-NET-3)
	"224.0.0.0/4",     // multicast
	"240.0.0.0/4",     // reserved, 255.255.255.255/32 included

	// IPv6 (iana.org/assignments/iana-ipv6-special-registry).
	"::/128",         // unspecified
	"::1/128",        // loopback
	"64:ff9b:1::/48", // local use IPv4/IPv6 translation
	"100::/64",       // discard only
	"100:0:0:1::/64", // dummy prefix
	"2001::/23",      // IETF protocol assignments, Teredo and 2001:2::/48 included
	"2001:db8::/32",  // documentation
	"3fff::/20",      // documentation
	"5f00::/16",      // segment routing SIDs
	"fc00::/7",       // unique local, the AWS metadata address fd00:ec2::254 included
	"fe80::/10",      // link local
	"ff00::/8",       // multicast
)

// The IPv6 ranges that carry an IPv4 address.
var (
	// global is the only IPv6 range IANA allocates for global unicast.
	global = netip.MustParsePrefix("2000::/3")
	// nat64 is the well-known NAT64 prefix (RFC 6052); the IPv4 address is
	// the last 4 bytes.
	nat64 = netip.MustParsePrefix("64:ff9b::/96")
	// sixToFour is the 6to4 prefix (RFC 3056); the IPv4 address is bytes 2
	// to 5.
	sixToFour = netip.MustParsePrefix("2002::/16")
)

// prefixes parses each range.
func prefixes(ranges ...string) []netip.Prefix {
	ps := make([]netip.Prefix, len(ranges))
	for i, r := range ranges {
		ps[i] = netip.MustParsePrefix(r)
	}

	return ps
}

// Allowed reports whether a client may connect to a: it is public, or it
// is in allow. An IPv4-mapped, NAT64 or 6to4 address counts as the IPv4
// address it carries.
func Allowed(a netip.Addr, allow []netip.Prefix) bool {
	// Drop the zone and unmap ::ffff:a.b.c.d to a.b.c.d.
	a = a.WithZone("").Unmap()
	if in(a, allow) {
		return true
	}

	// Check an address that carries an IPv4 address by that address.
	if v4, ok := embedded(a); ok {
		return in(v4, allow) || public(v4)
	}

	return public(a)
}

// embedded returns the IPv4 address a NAT64 or 6to4 address carries.
func embedded(a netip.Addr) (netip.Addr, bool) {
	b := a.As16()

	switch {
	case nat64.Contains(a):
		return netip.AddrFrom4([4]byte(b[12:])), true
	case sixToFour.Contains(a):
		return netip.AddrFrom4([4]byte(b[2:6])), true
	}

	return netip.Addr{}, false
}

// public reports whether a is outside every blocked range, and, for IPv6,
// inside the global unicast range.
func public(a netip.Addr) bool {
	if !a.IsValid() || a.Is6() && !global.Contains(a) {
		return false
	}

	return !in(a, blocked)
}

// in reports whether a range in ps holds a.
func in(a netip.Addr, ps []netip.Prefix) bool {
	return slices.ContainsFunc(ps, func(p netip.Prefix) bool { return p.Contains(a) })
}
