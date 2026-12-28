package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type announceReq struct {
	hash, id       [20]byte
	port           int
	up, down, left int64
	event          string // "", started, completed, stopped
	want           int
	seeds          *int // set to how many people have everything, if the tracker says
}

var trackerHTTP = &http.Client{Timeout: 25 * time.Second, Transport: func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	d := &net.Dialer{Timeout: 15 * time.Second}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if v4only.Load() {
			network = "tcp4"
		}
		return d.DialContext(ctx, network, addr)
	}
	return t
}()}

func announce(ctx context.Context, tr string, r announceReq) (peers []netip.AddrPort, interval time.Duration, err error) {
	if strings.HasPrefix(tr, "udp:") {
		return announceUDP(ctx, tr, r)
	}
	return announceHTTP(ctx, tr, r)
}

func pctEscape(b []byte) string {
	var s strings.Builder
	for _, c := range b {
		fmt.Fprintf(&s, "%%%02X", c)
	}
	return s.String()
}

func announceHTTP(ctx context.Context, tr string, r announceReq) ([]netip.AddrPort, time.Duration, error) {
	u, err := url.Parse(tr)
	if err != nil {
		return nil, 0, err
	}
	q := fmt.Sprintf("info_hash=%s&peer_id=%s&port=%d&uploaded=%d&downloaded=%d&left=%d&compact=1&numwant=%d",
		pctEscape(r.hash[:]), pctEscape(r.id[:]), r.port, r.up, r.down, r.left, r.want)
	if r.event != "" {
		q += "&event=" + r.event
	}
	if u.RawQuery != "" {
		q = u.RawQuery + "&" + q
	}
	u.RawQuery = q
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := trackerHTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, 0, err
	}
	v, _, _, err := bdecode(b)
	m, ok := v.(map[string]any)
	if err != nil || !ok {
		return nil, 0, fmt.Errorf("tracker replied with HTTP %d", resp.StatusCode)
	}
	if f := bstr(m, "failure reason"); f != "" {
		return nil, 0, errors.New(f)
	}
	if _, ok := m["complete"]; ok && r.seeds != nil {
		*r.seeds = max(0, int(bint(m, "complete")))
	}
	var out []netip.AddrPort
	switch p := m["peers"].(type) {
	case string:
		out = compact([]byte(p), 4)
	case []any:
		for _, x := range p {
			if pm, ok := x.(map[string]any); ok {
				if a, err := netip.ParseAddr(bstr(pm, "ip")); err == nil {
					out = append(out, netip.AddrPortFrom(a.Unmap(), uint16(bint(pm, "port"))))
				}
			}
		}
	}
	out = append(out, compact([]byte(bstr(m, "peers6")), 16)...)
	return out, time.Duration(bint(m, "interval")) * time.Second, nil
}

func compact(b []byte, ipLen int) []netip.AddrPort {
	var out []netip.AddrPort
	for ; len(b) >= ipLen+2; b = b[ipLen+2:] {
		a, _ := netip.AddrFromSlice(b[:ipLen])
		out = append(out, netip.AddrPortFrom(a.Unmap(), binary.BigEndian.Uint16(b[ipLen:])))
	}
	return out
}

func compactAddr(a netip.AddrPort) []byte {
	return binary.BigEndian.AppendUint16(a.Addr().Unmap().AsSlice(), a.Port())
}

func announceUDP(ctx context.Context, tr string, r announceReq) ([]netip.AddrPort, time.Duration, error) {
	u, err := url.Parse(tr)
	if err != nil {
		return nil, 0, err
	}
	if u.Port() == "" {
		return nil, 0, errors.New("tracker address has no port")
	}
	var d net.Dialer
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	c, err := d.DialContext(ctx, "udp", u.Host)
	if err != nil {
		return nil, 0, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()

	buf := make([]byte, 65536)
	be := binary.BigEndian
	call := func(req []byte, action uint32, minLen int) ([]byte, error) {
		tid := req[12:16]
		var last error
		for try := 0; try < 3; try++ {
			if _, err := c.Write(req); err != nil {
				return nil, err
			}
			c.SetReadDeadline(time.Now().Add(time.Duration(4*(try+1)) * time.Second))
			for {
				n, err := c.Read(buf)
				if err != nil {
					last = err
					break
				}
				if n < 8 || string(buf[4:8]) != string(tid) {
					continue
				}
				if be.Uint32(buf) == 3 {
					return nil, errors.New(strings.ToValidUTF8(string(buf[8:n]), "?"))
				}
				if be.Uint32(buf) == action && n >= minLen {
					return buf[:n], nil
				}
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, last
	}
	req := make([]byte, 16)
	be.PutUint64(req, 0x41727101980)
	rand.Read(req[12:16])
	resp, err := call(req, 0, 16)
	if err != nil {
		return nil, 0, err
	}
	a := make([]byte, 98)
	copy(a, resp[8:16])
	be.PutUint32(a[8:], 1)
	rand.Read(a[12:16])
	copy(a[16:], r.hash[:])
	copy(a[36:], r.id[:])
	be.PutUint64(a[56:], uint64(r.down))
	be.PutUint64(a[64:], uint64(r.left))
	be.PutUint64(a[72:], uint64(r.up))
	be.PutUint32(a[80:], map[string]uint32{"": 0, "completed": 1, "started": 2, "stopped": 3}[r.event])
	copy(a[88:92], r.hash[8:12]) // key
	be.PutUint32(a[92:], uint32(int32(r.want)))
	be.PutUint16(a[96:], uint16(r.port))
	if p := u.RequestURI(); p != "/" && p != "" && len(p) < 256 { // BEP 41
		a = append(append(a, 2, byte(len(p))), p...)
	}
	resp, err = call(a, 1, 20)
	if err != nil {
		return nil, 0, err
	}
	if r.seeds != nil {
		*r.seeds = int(be.Uint32(resp[16:]) & 0x7fffffff)
	}
	ipLen := 4
	if ra, ok := c.RemoteAddr().(*net.UDPAddr); ok && ra.IP.To4() == nil {
		ipLen = 16
	}
	return compact(resp[20:], ipLen), time.Duration(be.Uint32(resp[8:])) * time.Second, nil
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }
func itoa(n int) string { return strconv.Itoa(n) }
