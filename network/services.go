package network

import (
	"context"
	"encoding/binary"
	"errors"
	"golang.org/x/net/dns/dnsmessage"
	"io"
	"net"
	"net/netip"
	"strings"
	"time"
)

func (g *Gateway) arp(frame []byte) {
	if len(frame) < 42 {
		return
	}
	p := frame[14:]
	if binary.BigEndian.Uint16(p) != 1 || binary.BigEndian.Uint16(p[2:]) != 0x0800 || p[4] != 6 || p[5] != 4 || binary.BigEndian.Uint16(p[6:]) != 1 {
		return
	}
	target := [4]byte(p[24:28])
	if target != gatewayIP && target != dnsIP {
		return
	}
	resp := append([]byte(nil), p[:28]...)
	binary.BigEndian.PutUint16(resp[6:], 2)
	copy(resp[8:], gatewayMAC[:])
	copy(resp[14:], target[:])
	copy(resp[18:], p[8:14])
	copy(resp[24:], p[14:18])
	g.enqueue(ethernet(0x0806, resp, [6]byte(p[8:14])))
}
func sum16(b []byte) uint16 {
	var s uint32
	for len(b) >= 2 {
		s += uint32(binary.BigEndian.Uint16(b))
		b = b[2:]
	}
	if len(b) > 0 {
		s += uint32(b[0]) << 8
	}
	for s>>16 != 0 {
		s = (s & 65535) + (s >> 16)
	}
	return ^uint16(s)
}
func ipv4packet(src, dst [4]byte, proto byte, data []byte) []byte {
	b := make([]byte, 20+len(data))
	b[0] = 0x45
	b[8] = 64
	b[9] = proto
	binary.BigEndian.PutUint16(b[2:], uint16(len(b)))
	copy(b[12:], src[:])
	copy(b[16:], dst[:])
	binary.BigEndian.PutUint16(b[10:], sum16(b[:20]))
	copy(b[20:], data)
	return b
}
func udpPacket(src, dst [4]byte, sport, dport uint16, data []byte) []byte {
	u := make([]byte, 8+len(data))
	binary.BigEndian.PutUint16(u, sport)
	binary.BigEndian.PutUint16(u[2:], dport)
	binary.BigEndian.PutUint16(u[4:], uint16(len(u)))
	copy(u[8:], data)
	return ipv4packet(src, dst, 17, u)
}
func (g *Gateway) dhcp(d []byte) {
	if len(d) < 240 || d[0] != 1 || d[1] != 1 || d[2] != 6 || binary.BigEndian.Uint32(d[236:]) != 0x63825363 {
		return
	}
	var kind byte
	var requested [4]byte
	for b := d[240:]; len(b) > 0; {
		code := b[0]
		b = b[1:]
		if code == 0 {
			continue
		}
		if code == 255 {
			break
		}
		if len(b) < 1 || int(b[0]) > len(b)-1 {
			return
		}
		v := b[1 : 1+int(b[0])]
		b = b[1+len(v):]
		switch code {
		case 53:
			if len(v) == 1 {
				kind = v[0]
			}
		case 54:
			if len(v) == 4 && [4]byte(v) != gatewayIP {
				return
			}
		case 50:
			if len(v) == 4 {
				requested = [4]byte(v)
			}
		}
	}
	reply := byte(0)
	switch kind {
	case 1:
		reply = 2
	case 3:
		reply = 5
		if requested != [4]byte{} && requested != guestIP {
			reply = 6
		}
	default:
		return
	}
	b := make([]byte, 240, 320)
	b[0] = 2
	b[1] = 1
	b[2] = 6
	copy(b[4:8], d[4:8])
	copy(b[10:12], d[10:12])
	if reply != 6 {
		copy(b[16:], guestIP[:])
	}
	copy(b[20:], gatewayIP[:])
	copy(b[28:44], d[28:44])
	copy(b[236:], d[236:240])
	b = append(b, 53, 1, reply, 54, 4)
	b = append(b, gatewayIP[:]...)
	if reply != 6 {
		b = append(b, 1, 4, 255, 255, 255, 0, 3, 4)
		b = append(b, gatewayIP[:]...)
		b = append(b, 6, 4)
		b = append(b, dnsIP[:]...)
		b = append(b, 51, 4, 0, 1, 81, 128)
	}
	b = append(b, 255)
	for len(b) < 300 {
		b = append(b, 0)
	}
	destination := [4]byte{255, 255, 255, 255}
	mac := [6]byte{255, 255, 255, 255, 255, 255}
	if [4]byte(d[12:16]) == guestIP && reply == 5 {
		destination = guestIP
		mac = [6]byte(d[28:34])
	}
	g.enqueue(ethernet(0x0800, udpPacket(gatewayIP, destination, 67, 68, b), mac))
}
func (g *Gateway) fakeIP(name string) ([4]byte, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ip, ok := g.names[name]; ok {
		return ip, true
	}
	n := len(g.names) + 1
	if n >= 2*65536-1 {
		return [4]byte{}, false
	}
	ip := [4]byte{198, byte(18 + (n >> 16)), byte(n >> 8), byte(n)}
	g.names[name] = ip
	g.reverse[ip] = name
	return ip, true
}
func (g *Gateway) dns(query []byte) []byte {
	var req dnsmessage.Message
	if req.Unpack(query) != nil || req.Response {
		return nil
	}
	r := dnsmessage.Message{Header: dnsmessage.Header{ID: req.ID, Response: true, RecursionDesired: req.RecursionDesired, RecursionAvailable: true}, Questions: req.Questions}
	if len(req.Questions) != 1 || req.OpCode != 0 {
		r.RCode = dnsmessage.RCodeFormatError
	} else {
		q := req.Questions[0]
		if q.Type == dnsmessage.TypeA && q.Class == dnsmessage.ClassINET {
			name := strings.TrimSuffix(strings.ToLower(q.Name.String()), ".")
			var ips [][4]byte
			var viaTunnel bool
			if t := g.cfg.Tunnel; t != nil {
				ctx, cancel := context.WithTimeout(g.ctx, 5*time.Second)
				resolved, handled, err := t.LookupIPv4(ctx, name)
				cancel()
				viaTunnel = handled
				if handled {
					if err != nil {
						r.RCode = dnsmessage.RCodeServerFailure
					}
					for _, v := range resolved {
						if v.Is4() {
							ips = append(ips, v.As4())
						}
					}
				}
			}
			if !viaTunnel && (g.proxy != nil || g.cfg.RemoteDNS) {
				if ip, ok := g.fakeIP(name); ok {
					ips = append(ips, ip)
				} else {
					r.RCode = dnsmessage.RCodeServerFailure
				}
			} else if !viaTunnel {
				ctx, cancel := context.WithTimeout(g.ctx, 5*time.Second)
				defer cancel()
				var addresses []netip.Addr
				var e error
				if g.cfg.Transport != nil {
					addresses, e = g.cfg.Transport.LookupIPv4(ctx, name)
				} else {
					addresses, e = net.DefaultResolver.LookupNetIP(ctx, "ip4", q.Name.String())
				}
				if e != nil {
					if de, ok := e.(*net.DNSError); ok && de.IsNotFound {
						r.RCode = dnsmessage.RCodeNameError
					} else {
						r.RCode = dnsmessage.RCodeServerFailure
					}
				}
				for _, a := range addresses {
					if a.Unmap().Is4() {
						ips = append(ips, a.Unmap().As4())
					}
				}
			}
			for _, ip := range ips {
				r.Answers = append(r.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60}, Body: &dnsmessage.AResource{A: ip}})
			}
		}
	}
	out, e := r.Pack()
	if e != nil {
		return nil
	}
	return out
}
func (g *Gateway) udpDNS(c net.Conn) {
	stop := context.AfterFunc(g.ctx, func() { c.Close() })
	defer stop()
	buf := make([]byte, 65535)
	for {
		c.SetDeadline(time.Now().Add(30 * time.Second))
		n, e := c.Read(buf)
		if e != nil {
			return
		}
		b := g.dns(buf[:n])
		if len(b) > 0 {
			if _, e = c.Write(b); e != nil {
				return
			}
		}
	}
}
func (g *Gateway) tcpDNS(c net.Conn) {
	for {
		c.SetDeadline(time.Now().Add(30 * time.Second))
		var length [2]byte
		if _, e := io.ReadFull(c, length[:]); e != nil {
			return
		}
		b := make([]byte, binary.BigEndian.Uint16(length[:]))
		if _, e := io.ReadFull(c, b); e != nil {
			return
		}
		r := g.dns(b)
		if len(r) == 0 {
			return
		}
		binary.BigEndian.PutUint16(length[:], uint16(len(r)))
		if _, e := c.Write(length[:]); e != nil {
			return
		}
		if _, e := c.Write(r); e != nil {
			return
		}
	}
}

// ProxyNames returns guest DNS names in synthetic-address allocation order.
func (g *Gateway) ProxyNames() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	names := make([]string, len(g.names))
	for name, ip := range g.names {
		i := (int(ip[1])-18)<<16 | int(ip[2])<<8 | int(ip[3])
		names[i-1] = name
	}
	return names
}

// RestoreProxyNames restores the guest's cached addresses before the NIC starts.
func (g *Gateway) RestoreProxyNames(names []string) error {
	if len(names) > 2*65536-2 {
		return errors.New("too many proxy names in snapshot")
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if name == "" || seen[name] {
			return errors.New("invalid proxy name in snapshot")
		}
		seen[name] = true
	}
	if len(names) > 0 && g.proxy == nil && !g.cfg.RemoteDNS {
		return errors.New("snapshot requires remote DNS")
	}
	for _, name := range names {
		g.fakeIP(name)
	}
	return nil
}
