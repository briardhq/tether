package server

import (
	"net"
	"net/netip"
	"testing"
)

// The forms an address arrives in are the kernel's to choose: a listener on every address hands
// over an IPv4 client as an IPv6 one, and a link-local client with the interface it came by.
// Neither may turn a client that is on the list away.
func TestAllowedReadsTheAddressInEveryFormItArrivesIn(t *testing.T) {
	list := []netip.Prefix{
		netip.MustParsePrefix("10.44.182.0/24"),
		netip.MustParsePrefix("192.168.1.7/32"),
		netip.MustParsePrefix("fe80::/64"),
	}
	for _, tc := range []struct {
		from  net.Addr
		allow []netip.Prefix
		want  bool
	}{
		{from: tcp("203.0.113.9", ""), allow: nil, want: true},
		{from: tcp("10.44.182.1", ""), allow: list, want: true},
		{from: tcp("192.168.1.7", ""), allow: list, want: true},
		{from: tcp("192.168.1.8", ""), allow: list, want: false},
		{from: tcp("10.44.183.1", ""), allow: list, want: false},
		{from: &net.TCPAddr{IP: net.ParseIP("10.44.182.1").To16(), Port: 1}, allow: list, want: true},
		{from: tcp("fe80::1", "eth0"), allow: list, want: true},
		{from: tcp("2001:db8::1", ""), allow: list, want: false},
		// The machine tether runs on has no privilege here.
		{from: tcp("127.0.0.1", ""), allow: list, want: false},
		// No address to compare is no reason to let it in.
		{from: &net.UnixAddr{Name: "x", Net: "unix"}, allow: list, want: false},
	} {
		if got := allowed(tc.from, tc.allow); got != tc.want {
			t.Errorf("allowed(%v, %v) = %v, want %v", tc.from, tc.allow, got, tc.want)
		}
	}
}

func tcp(ip, zone string) net.Addr {
	return &net.TCPAddr{IP: net.ParseIP(ip), Zone: zone, Port: 40000}
}
