package network

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"time"
)

type socksProxy struct {
	address, user, password string
	auth                    bool
}

func parseProxy(raw string) (*socksProxy, error) {
	u, e := url.Parse(raw)
	if e != nil {
		return nil, e
	}
	if (u.Scheme != "socks5" && u.Scheme != "socks5h") || u.Hostname() == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("expected socks5://[user:password@]host[:port]")
	}
	port := u.Port()
	if port == "" {
		port = "1080"
	}
	if _, e = strconv.ParseUint(port, 10, 16); e != nil {
		return nil, e
	}
	p := &socksProxy{address: net.JoinHostPort(u.Hostname(), port)}
	if u.User != nil {
		p.auth = true
		p.user = u.User.Username()
		p.password, _ = u.User.Password()
		if len(p.user) > 255 || len(p.password) > 255 || p.user == "" {
			return nil, errors.New("invalid SOCKS5 credentials")
		}
	}
	return p, nil
}
func socksAddr(host string, port uint16) ([]byte, error) {
	var b []byte
	if ip, e := netip.ParseAddr(host); e == nil {
		ip = ip.Unmap()
		if ip.Is4() {
			b = append(b, 1)
		} else {
			b = append(b, 4)
		}
		b = append(b, ip.AsSlice()...)
	} else {
		if host == "" || len(host) > 255 {
			return nil, errors.New("invalid SOCKS5 destination")
		}
		b = append([]byte{3, byte(len(host))}, host...)
	}
	return binary.BigEndian.AppendUint16(b, port), nil
}
func readAddr(r io.Reader) (string, uint16, error) {
	var a [1]byte
	if _, e := io.ReadFull(r, a[:]); e != nil {
		return "", 0, e
	}
	size := 0
	switch a[0] {
	case 1:
		size = 4
	case 4:
		size = 16
	case 3:
		var n [1]byte
		if _, e := io.ReadFull(r, n[:]); e != nil {
			return "", 0, e
		}
		size = int(n[0])
	default:
		return "", 0, errors.New("invalid SOCKS5 address type")
	}
	b := make([]byte, size+2)
	if _, e := io.ReadFull(r, b); e != nil {
		return "", 0, e
	}
	host := string(b[:size])
	if a[0] != 3 {
		host = net.IP(b[:size]).String()
	}
	return host, binary.BigEndian.Uint16(b[size:]), nil
}
func (p *socksProxy) request(ctx context.Context, cmd byte, host string, port uint16) (net.Conn, string, uint16, error) {
	a, e := socksAddr(host, port)
	if e != nil {
		return nil, "", 0, e
	}
	d := net.Dialer{Timeout: 20 * time.Second}
	c, e := d.DialContext(ctx, "tcp", p.address)
	if e != nil {
		return nil, "", 0, e
	}
	ok := false
	defer func() {
		if !ok {
			c.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	deadline := time.Now().Add(20 * time.Second)
	if dl, has := ctx.Deadline(); has && dl.Before(deadline) {
		deadline = dl
	}
	c.SetDeadline(deadline)
	method := byte(0)
	if p.auth {
		method = 2
	}
	if _, e = c.Write([]byte{5, 1, method}); e != nil {
		return nil, "", 0, e
	}
	var reply [2]byte
	if _, e = io.ReadFull(c, reply[:]); e != nil {
		return nil, "", 0, e
	}
	if reply != [2]byte{5, method} {
		return nil, "", 0, errors.New("SOCKS5 authentication method rejected")
	}
	if p.auth {
		b := append([]byte{1, byte(len(p.user))}, p.user...)
		b = append(b, byte(len(p.password)))
		b = append(b, p.password...)
		if _, e = c.Write(b); e != nil {
			return nil, "", 0, e
		}
		if _, e = io.ReadFull(c, reply[:]); e != nil {
			return nil, "", 0, e
		}
		if reply != [2]byte{1, 0} {
			return nil, "", 0, errors.New("SOCKS5 authentication failed")
		}
	}
	if _, e = c.Write(append([]byte{5, cmd, 0}, a...)); e != nil {
		return nil, "", 0, e
	}
	var h [3]byte
	if _, e = io.ReadFull(c, h[:]); e != nil {
		return nil, "", 0, e
	}
	if h[0] != 5 || h[1] != 0 || h[2] != 0 {
		return nil, "", 0, fmt.Errorf("SOCKS5 command %d refused (status %d)", cmd, h[1])
	}
	bound, bp, e := readAddr(c)
	if e != nil {
		return nil, "", 0, e
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		return nil, "", 0, err
	}
	ok = true
	return c, bound, bp, nil
}

type relay struct {
	net.Conn
	control net.Conn
	header  []byte
	rx      []byte
}

func (r *relay) Close() error { r.control.Close(); return r.Conn.Close() }
func (r *relay) Write(b []byte) (int, error) {
	if len(b)+len(r.header) > 65507 {
		return 0, errors.New("SOCKS5 datagram exceeds UDP payload size")
	}
	p := make([]byte, len(r.header)+len(b))
	copy(p, r.header)
	copy(p[len(r.header):], b)
	if _, e := r.Conn.Write(p); e != nil {
		return 0, e
	}
	return len(b), nil
}
func (r *relay) Read(b []byte) (int, error) {
	for {
		n, e := r.Conn.Read(r.rx)
		if e != nil {
			return 0, e
		}
		if n < 4 || r.rx[0] != 0 || r.rx[1] != 0 || r.rx[2] != 0 {
			continue
		}
		at := 4
		switch r.rx[3] {
		case 1:
			at += 4
		case 4:
			at += 16
		case 3:
			if n < 5 {
				continue
			}
			at += 1 + int(r.rx[4])
		default:
			continue
		}
		at += 2
		if at > n {
			continue
		}
		return copy(b, r.rx[at:n]), nil
	}
}
func (p *socksProxy) dialUDP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	c, h, bp, e := p.request(ctx, 3, "0.0.0.0", 0)
	if e != nil {
		return nil, e
	}
	if ip, e := netip.ParseAddr(h); e == nil && ip.IsUnspecified() {
		h, _, _ = net.SplitHostPort(c.RemoteAddr().String())
	}
	dst, e := socksAddr(host, port)
	if e != nil {
		c.Close()
		return nil, e
	}
	sock, e := (&net.Dialer{}).DialContext(ctx, "udp", net.JoinHostPort(h, strconv.Itoa(int(bp))))
	if e != nil {
		c.Close()
		return nil, e
	}
	r := &relay{Conn: sock, control: c, header: append([]byte{0, 0, 0}, dst...), rx: make([]byte, 65535)}
	go func() { io.Copy(io.Discard, c); sock.Close() }()
	return r, nil
}
