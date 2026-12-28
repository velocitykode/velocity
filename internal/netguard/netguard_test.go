package netguard

import (
	"net/netip"
	"testing"
)

// TestAllowed checks the address check against every IANA special purpose
// block marked Globally Reachable False, the addresses that carry an IPv4
// address, and public addresses that must pass.
func TestAllowed(t *testing.T) {
	for addr, want := range map[string]bool{
		// Public.
		"93.184.215.14": true, "8.8.8.8": true, "1.1.1.1": true, "100.63.255.255": true, "100.128.0.0": true,
		"172.15.255.255": true, "172.32.0.0": true, "192.0.1.0": true, "192.169.0.0": true, "198.17.255.255": true,
		"198.20.0.0": true, "223.255.255.255": true, "2606:4700::1111": true, "2a00:1450:4001::1": true,
		"::ffff:8.8.8.8": true, "64:ff9b::808:808": true, "2002:808:808::1": true, "2001:200::1": true,

		// IPv4 blocks.
		"0.0.0.0": false, "0.255.255.255": false, "10.0.0.0": false, "10.255.255.255": false,
		"100.64.0.0": false, "100.127.255.255": false, "127.0.0.1": false, "127.255.255.255": false,
		"169.254.0.0": false, "169.254.169.254": false, "169.254.255.255": false,
		"172.16.0.0": false, "172.31.255.255": false, "192.0.0.0": false, "192.0.0.7": false,
		"192.0.0.8": false, "192.0.0.170": false, "192.0.0.171": false, "192.0.0.255": false,
		"192.0.2.0": false, "192.88.99.1": false, "192.88.99.2": false, "192.0.2.255": false, "192.168.0.0": false, "192.168.255.255": false,
		"198.18.0.0": false, "198.19.255.255": false, "198.51.100.0": false, "198.51.100.255": false,
		"203.0.113.0": false, "203.0.113.255": false, "224.0.0.0": false, "239.255.255.255": false,
		"240.0.0.0": false, "255.255.255.254": false, "255.255.255.255": false,

		// IPv6 blocks.
		"::": false, "::1": false, "::ffff:127.0.0.1": false, "::ffff:169.254.169.254": false,
		"::ffff:0.0.0.0": false, "::127.0.0.1": false, "::8.8.8.8": false,
		"64:ff9b::a9fe:a9fe": false, "64:ff9b::7f00:1": false, "64:ff9b::a00:1": false, "64:ff9b::": false,
		"64:ff9b:1::": false, "64:ff9b:1:ffff:ffff:ffff:ffff:ffff": false,
		"100::": false, "100::ffff:ffff:ffff:ffff": false, "100:0:0:1::": false,
		"2001::": false, "2001:1ff:ffff:ffff:ffff:ffff:ffff:ffff": false, "2001:2::1": false,
		"2001:db8::": false, "2001:db8:ffff:ffff:ffff:ffff:ffff:ffff": false,
		"2002:a9fe:a9fe::": false, "2002:7f00:1::1": false, "2002::": false,
		"3fff::": false, "3fff:fff:ffff:ffff:ffff:ffff:ffff:ffff": false, "5f00::": false,
		"fc00::": false, "fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff": false, "fd00:ec2::254": false,
		"fe80::": false, "febf:ffff:ffff:ffff:ffff:ffff:ffff:ffff": false, "fe80::1%en0": false,
		"fec0::1": false, "ff00::": false, "ff02::1": false, "4000::1": false, "1fff:ffff::1": false,
	} {
		if got := Allowed(netip.MustParseAddr(addr), nil); got != want {
			t.Errorf("Allowed(%s) = %v, want %v", addr, got, want)
		}
	}

	if Allowed(netip.Addr{}, nil) {
		t.Error("the zero Addr is allowed")
	}
}

// TestAllowedAllow checks that Allow opens what it names, by the address or
// by the IPv4 address it carries, and that a zone does not hide an address.
func TestAllowedAllow(t *testing.T) {
	allow := []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16"), netip.MustParsePrefix("fe80::/10")}
	for addr, want := range map[string]bool{
		"10.20.3.4": true, "::ffff:10.20.3.4": true, "64:ff9b::a14:304": true, "2002:a14:304::": true,
		"fe80::1%en0": true, "10.21.0.1": false, "169.254.169.254": false, "fd00:ec2::254": false,
	} {
		if got := Allowed(netip.MustParseAddr(addr), allow); got != want {
			t.Errorf("Allowed(%s) = %v, want %v", addr, got, want)
		}
	}
}
