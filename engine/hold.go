package main

import (
	"net"
	"net/netip"
	"sync/atomic"
)

// Everything can be held at once: by the person (Pause All), or because the VPN
// they rely on isn't there. Held torrents carry on by themselves afterwards.
const (
	holdUser = 1
	holdVPN  = 2
)

// v4only keeps trackers off IPv6 while the VPN carries only IPv4.
var v4only atomic.Bool

// checkVPN looks at whether internet traffic is going through a VPN.
func (e *Engine) checkVPN() {
	e.mu.Lock()
	on := e.set.VPN
	user := e.set.AllPaused
	e.mu.Unlock()
	h := int32(0)
	if user {
		h |= holdUser
	}
	no6 := false
	if on {
		v4, v6, has6 := vpnState()
		if v4 == "" {
			h |= holdVPN
		}
		no6 = has6 && !v6 // IPv6 would go around it
	}
	e.no6.Store(no6)
	v4only.Store(no6)
	e.dht.mute.Store(h&holdVPN != 0)
	e.hold.Store(h)
}

// vpnState names the VPN that IPv4 traffic uses, if any, and says whether there
// is IPv6 and whether the VPN carries that too. Asking the system for a route
// sends nothing.
var vpnState = func() (v4 string, v6, has6 bool) {
	if ip := routeIP("udp4", "1.1.1.1:53"); ip.IsValid() {
		v4 = vpnName(ip)
	}
	if ip := routeIP("udp6", "[2606:4700:4700::1111]:53"); ip.IsValid() {
		has6, v6 = true, vpnName(ip) != ""
	}
	return
}

func routeIP(kind, to string) (a netip.Addr) {
	c, err := net.Dial(kind, to)
	if err != nil {
		return
	}
	defer c.Close()
	a, _ = netip.AddrFromSlice(c.LocalAddr().(*net.UDPAddr).IP)
	return a.Unmap()
}

// ifaceOf finds the network connection that has address ip.
func ifaceOf(ip netip.Addr) *net.Interface {
	l, _ := net.Interfaces()
	for i := range l {
		as, _ := l[i].Addrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok {
				if x, ok := netip.AddrFromSlice(n.IP); ok && x.Unmap() == ip {
					return &l[i]
				}
			}
		}
	}
	return nil
}

func (e *Engine) pauseAll(on bool) {
	e.mu.Lock()
	e.set.AllPaused = on
	e.mu.Unlock()
	e.checkVPN()
	e.schedule(false)
	e.save()
}
