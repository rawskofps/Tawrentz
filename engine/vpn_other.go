//go:build !windows

package main

import (
	"net"
	"net/netip"
	"strings"
)

// vpnName is the name of the VPN connection with address ip, or "".
func vpnName(ip netip.Addr) string {
	f := ifaceOf(ip)
	if f == nil || f.Flags&net.FlagLoopback != 0 {
		return ""
	}
	n := strings.ToLower(f.Name)
	for _, p := range []string{"utun", "tun", "tap", "wg", "ppp", "ipsec", "nordlynx", "proton"} {
		if strings.HasPrefix(n, p) {
			return f.Name
		}
	}
	return ""
}
