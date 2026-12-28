package main

import (
	"bytes"
	"net"
	"net/netip"
	"strings"
	"syscall"
	"unsafe"
)

// vpnName is the name of the VPN connection with address ip, or "".
func vpnName(ip netip.Addr) string {
	f := ifaceOf(ip)
	if f == nil || f.Flags&net.FlagLoopback != 0 {
		return ""
	}
	var n uint32
	syscall.GetAdaptersInfo(nil, &n)
	desc := ""
	for range 3 {
		if n < uint32(unsafe.Sizeof(syscall.IpAdapterInfo{})) {
			break
		}
		b := make([]byte, n)
		a := (*syscall.IpAdapterInfo)(unsafe.Pointer(&b[0]))
		if err := syscall.GetAdaptersInfo(a, &n); err != nil {
			continue
		}
		for ; a != nil; a = a.Next {
			if int(a.Index) == f.Index {
				desc = string(bytes.TrimRight(a.Description[:], "\x00"))
				if i := strings.IndexByte(desc, 0); i >= 0 {
					desc = desc[:i]
				}
				if a.Type == 131 || a.Type == 53 {
					return f.Name
				}
			}
		}
		break
	}
	s := strings.ToLower(f.Name + " " + desc)
	for _, p := range []string{"vpn", "tap-", "tap0", "tunnel", "wireguard", "wintun", "nordlynx", "openvpn", "proton", "mullvad", "tailscale", "warp", "wan miniport"} {
		if strings.Contains(s, p) {
			return f.Name
		}
	}
	if f.Flags&net.FlagPointToPoint != 0 {
		return f.Name
	}
	return ""
}
