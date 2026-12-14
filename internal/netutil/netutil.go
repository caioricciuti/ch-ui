// Package netutil holds address checks shared by the outbound HTTP guards.
package netutil

import "net"

var sharedOrNAT64 = func() []*net.IPNet {
	var out []*net.IPNet
	for _, cidr := range []string{
		"100.64.0.0/10",  // carrier NAT, Tailscale, some cloud internals
		"64:ff9b::/96",   // NAT64: an IPv4 address in disguise
		"64:ff9b:1::/48", // local-use NAT64
	} {
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(err)
		}
		out = append(out, n)
	}
	return out
}()

// IsSharedOrNAT64 reports whether ip is in a range that is not public but
// that net.IP.IsPrivate does not cover.
func IsSharedOrNAT64(ip net.IP) bool {
	for _, n := range sharedOrNAT64 {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
