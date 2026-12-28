package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Asking the router to pass connections on to us: first NAT-PMP, then UPnP.
// Only addresses on the local network are ever contacted.

const (
	portLease = 2 * time.Hour
	portRenew = 50 * time.Minute
)

type Ports struct {
	mu    sync.Mutex
	state string // "", trying, open, failed
	ext   int    // the port others should use, 0 if unknown
	undo  func(context.Context)
	wake  chan struct{}
}

func (p *Ports) status() string { p.mu.Lock(); defer p.mu.Unlock(); return p.state }

func (p *Ports) set(state string, ext int, undo func(context.Context)) {
	p.mu.Lock()
	p.state, p.ext, p.undo = state, ext, undo
	p.mu.Unlock()
}

func (p *Ports) close(limit time.Duration) {
	p.mu.Lock()
	undo := p.undo
	p.undo, p.ext, p.state = nil, 0, ""
	p.mu.Unlock()
	if undo != nil {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		undo(ctx)
	}
}

func (p *Ports) changed() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// pubPort is the port to tell others about.
func (e *Engine) pubPort() int {
	e.ports.mu.Lock()
	defer e.ports.mu.Unlock()
	if e.ports.ext > 0 {
		return e.ports.ext
	}
	return e.port
}

func (e *Engine) keepPortsOpen() {
	p := e.ports
	for {
		e.mu.Lock()
		off := e.set.NoPorts
		e.mu.Unlock()
		wait := portRenew
		if off {
			p.close(5 * time.Second)
		} else {
			if p.status() != "open" {
				p.set("trying", 0, nil)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			ext, undo, err := openPort(ctx, e.port)
			cancel()
			if err != nil {
				p.set("failed", 0, nil)
				wait = 15 * time.Minute // the network may change
			} else {
				p.set("open", ext, undo)
			}
		}
		select {
		case <-time.After(wait):
		case <-p.wake:
		}
	}
}

func openPort(ctx context.Context, port int) (int, func(context.Context), error) {
	if gw := gateway(); gw.IsValid() && gw.Is4() && (gw.IsPrivate() || allowLocal) {
		if ext, err := natPMP(ctx, netip.AddrPortFrom(gw, 5351), port, port, portLease); err == nil {
			return ext, func(c context.Context) { natPMP(c, netip.AddrPortFrom(gw, 5351), port, 0, 0) }, nil
		}
	}
	return upnp(ctx, port)
}

// ---- NAT-PMP (RFC 6886)

func natPMP(ctx context.Context, gw netip.AddrPort, port, want int, lease time.Duration) (int, error) {
	c, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(gw))
	if err != nil {
		return 0, err
	}
	defer c.Close()
	be := binary.BigEndian
	ext := 0
	for _, op := range []byte{2, 1} { // TCP, then UDP on the same outside port
		q := make([]byte, 12)
		q[1] = op
		be.PutUint16(q[4:], uint16(port))
		be.PutUint16(q[6:], uint16(want))
		be.PutUint32(q[8:], uint32(lease/time.Second))
		ok := false
		b := make([]byte, 64)
		for try := 0; try < 4 && !ok; try++ {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			c.Write(q)
			c.SetReadDeadline(time.Now().Add(250 * time.Millisecond << try))
			for {
				n, err := c.Read(b)
				if err != nil {
					if ne, is := err.(net.Error); !is || !ne.Timeout() {
						return 0, err // nothing is listening there
					}
					break
				}
				if n >= 16 && b[0] == 0 && b[1] == 128+op && int(be.Uint16(b[8:])) == port {
					if code := be.Uint16(b[2:]); code != 0 {
						return 0, fmt.Errorf("the router said no (%d)", code)
					}
					ok = true
					break
				}
			}
		}
		if !ok {
			return 0, errors.New("no answer from the router")
		}
		got := int(be.Uint16(b[10:]))
		if op == 2 {
			ext, want = got, got
			if lease == 0 {
				want = 0
			}
		} else if got != ext && lease > 0 {
			return 0, errors.New("the router gave two different ports")
		}
	}
	return ext, nil
}

// ---- UPnP

var ssdpAddr = "239.255.255.250:1900"

type upnpService struct {
	Type    string `xml:"serviceType"`
	Control string `xml:"controlURL"`
}
type upnpDevice struct {
	Name     string        `xml:"friendlyName"`
	UDN      string        `xml:"UDN"`
	Services []upnpService `xml:"serviceList>service"`
	Devices  []upnpDevice  `xml:"deviceList>device"`
}

func (d *upnpDevice) find() *upnpService {
	return d.service(":WANIPConnection:", ":WANPPPConnection:")
}

func (d *upnpDevice) service(kinds ...string) *upnpService {
	for i, s := range d.Services {
		for _, k := range kinds {
			if strings.Contains(s.Type, k) {
				return &d.Services[i]
			}
		}
	}
	for i := range d.Devices {
		if s := d.Devices[i].service(kinds...); s != nil {
			return s
		}
	}
	return nil
}

// upnpHTTP never leaves the router: redirects are refused.
var upnpHTTP = &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func localIPs() []netip.Addr {
	var out []netip.Addr
	ifs, _ := net.Interfaces()
	for _, f := range ifs {
		if f.Flags&net.FlagUp == 0 || f.Flags&net.FlagPointToPoint != 0 || f.Flags&net.FlagLoopback != 0 && !allowLocal {
			continue
		}
		as, _ := f.Addrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok {
				if ip, ok := netip.AddrFromSlice(n.IP); ok && ip.Unmap().Is4() && (ip.Unmap().IsPrivate() || allowLocal) {
					out = append(out, ip.Unmap())
				}
			}
		}
	}
	return out
}

type ssdpFound struct{ loc, local string }

// ssdpSearch asks the local network for devices of the given types. The channel
// closes when ctx ends.
func ssdpSearch(ctx context.Context, types ...string) <-chan ssdpFound {
	ch := make(chan ssdpFound, 64)
	dst, err := net.ResolveUDPAddr("udp4", ssdpAddr)
	var wg sync.WaitGroup
	for _, ip := range localIPs() {
		if err != nil {
			break
		}
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip.AsSlice()})
		if err != nil {
			continue
		}
		context.AfterFunc(ctx, func() { c.Close() })
		go func() {
			for range 3 {
				for _, st := range types {
					c.WriteToUDP([]byte("M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: "+st+"\r\n\r\n"), dst)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(700 * time.Millisecond):
				}
			}
		}()
		wg.Go(func() {
			b := make([]byte, 4096)
			for {
				n, from, err := c.ReadFromUDPAddrPort(b)
				if err != nil {
					return
				}
				r, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(b[:n])), nil)
				if err != nil {
					continue
				}
				// The description must be on the very device that answered.
				u, err := url.Parse(r.Header.Get("Location"))
				if err != nil || u.Scheme != "http" || u.Hostname() != from.Addr().Unmap().String() || !from.Addr().Unmap().IsPrivate() && !allowLocal {
					continue
				}
				select {
				case ch <- ssdpFound{u.String(), ip.String()}:
				default:
				}
			}
		})
	}
	go func() { wg.Wait(); close(ch) }()
	return ch
}

func upnp(ctx context.Context, port int) (int, func(context.Context), error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := ssdpSearch(ctx, "urn:schemas-upnp-org:device:InternetGatewayDevice:1", "urn:schemas-upnp-org:device:InternetGatewayDevice:2")
	timeout := time.After(5 * time.Second)
	seen := map[string]bool{}
	last := errors.New("no router answered")
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				return 0, nil, errors.New("not on a local network")
			}
			if seen[f.loc] {
				continue
			}
			seen[f.loc] = true
			ext, undo, err := upnpMap(ctx, f.loc, f.local, port)
			if err == nil {
				return ext, undo, nil
			}
			last = err
		case <-timeout:
			return 0, nil, last
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		}
	}
}

func upnpMap(ctx context.Context, loc, local string, port int) (int, func(context.Context), error) {
	req, err := http.NewRequestWithContext(ctx, "GET", loc, nil)
	if err != nil {
		return 0, nil, err
	}
	r, err := upnpHTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer r.Body.Close()
	var root struct {
		Base   string     `xml:"URLBase"`
		Device upnpDevice `xml:"device"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&root); err != nil {
		return 0, nil, err
	}
	s := root.Device.find()
	base, _ := url.Parse(loc)
	if s == nil || base == nil {
		return 0, nil, errors.New("that router can’t open ports")
	}
	ctl, err := base.Parse(s.Control)
	if err != nil || ctl.Hostname() != base.Hostname() || ctl.Scheme != "http" {
		return 0, nil, errors.New("odd router description")
	}
	call := func(ctx context.Context, action string, args ...string) (string, error) {
		return soap(ctx, ctl.String(), s.Type, action, args...)
	}
	remove := func(ctx context.Context) {
		for _, proto := range []string{"TCP", "UDP"} {
			call(ctx, "DeletePortMapping", "NewRemoteHost", "", "NewExternalPort", strconv.Itoa(port), "NewProtocol", proto)
		}
	}
	for _, proto := range []string{"TCP", "UDP"} {
		add := func(lease string) (string, error) {
			return call(ctx, "AddPortMapping", "NewRemoteHost", "", "NewExternalPort", strconv.Itoa(port), "NewProtocol", proto, "NewInternalPort", strconv.Itoa(port),
				"NewInternalClient", local, "NewEnabled", "1", "NewPortMappingDescription", "Tawrentz", "NewLeaseDuration", lease)
		}
		out, err := add(strconv.Itoa(int(portLease / time.Second)))
		if err != nil && (strings.Contains(out, "725") || strings.Contains(out, "402")) { // only permanent mappings
			_, err = add("0")
		}
		if err != nil {
			remove(ctx)
			return 0, nil, err
		}
	}
	return port, remove, nil
}

// soap calls an action on a UPnP device and returns the raw reply.
func soap(ctx context.Context, ctl, service, action string, args ...string) (string, error) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:` + action + ` xmlns:u="` + esc(service) + `">`)
	for i := 0; i < len(args); i += 2 {
		b.WriteString("<" + args[i] + ">" + esc(args[i+1]) + "</" + args[i] + ">")
	}
	b.WriteString("</u:" + action + "></s:Body></s:Envelope>")
	req, err := http.NewRequestWithContext(ctx, "POST", ctl, strings.NewReader(b.String()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+service+"#"+action+`"`)
	r, err := upnpHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if r.StatusCode != 200 {
		return string(out), fmt.Errorf("device error %d", r.StatusCode)
	}
	return string(out), nil
}
