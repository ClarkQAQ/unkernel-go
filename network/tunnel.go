package network

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strings"
)

// Tunnel carries IPv4 packets for a guest interface over a userspace transport.
// SetReceiver(nil) detaches the gateway, allowing caller-owned tunnels to be reused.
type Tunnel interface {
	Address() netip.Addr
	Routes() []netip.Prefix
	SendIPv4([]byte)
	SetReceiver(func([]byte))
	LookupIPv4(context.Context, string) (addresses []netip.Addr, handled bool, err error)
}

// GuestTunnelSetup configures the tailnet address and preferred source routes in Linux.
func GuestTunnelSetup(t Tunnel) string {
	a := t.Address()
	if !a.Is4() {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "set -e\nip link show tailscale0 >/dev/null 2>&1 || ip link add tailscale0 type dummy\nip link set tailscale0 up\nip -4 addr flush dev tailscale0\nip addr add %s/32 dev tailscale0\n", a)
	for _, p := range t.Routes() {
		if p.Addr().Is4() {
			fmt.Fprintf(&b, "ip route replace %s via 10.0.2.2 src %s mtu 1280\n", p.Masked(), a)
		}
	}
	return b.String()
}
func (g *Gateway) tunnelPacket(p []byte) bool {
	t := g.cfg.Tunnel
	if t == nil {
		return false
	}
	dst := netip.AddrFrom4([4]byte(p[16:20]))
	if dst.IsMulticast() || dst.IsLoopback() || dst.As4() == [4]byte{255, 255, 255, 255} || dst.As4()[0] == 10 && dst.As4()[1] == 0 && dst.As4()[2] == 2 {
		return false
	}
	matched := false
	for _, r := range t.Routes() {
		if r.Contains(dst) {
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	// Linux marks TCP and UDP checksums partial for kwnet. Complete each
	// transport checksum after breaking up large offloaded TCP segments.
	original := p
	p = append([]byte(nil), p...)
	h := int(p[0]&15) * 4
	addr := t.Address()
	if !addr.Is4() || !g.outboundTunnel(p, h, addr.As4()) {
		return true
	}
	frag := binary.BigEndian.Uint16(p[6:])
	payload := p[h:]
	if frag&0x3fff != 0 {
		t.SendIPv4(p)
		return true
	}
	if p[9] == 6 && len(payload) >= 20 {
		tcp := int(payload[12]>>4) * 4
		if tcp < 20 || tcp > len(payload) {
			return true
		}
		if len(p) > 1280 {
			max := 1280 - h - tcp
			seq := binary.BigEndian.Uint32(payload[4:])
			id := binary.BigEndian.Uint16(p[4:])
			for off := 0; off < len(payload)-tcp; {
				sz := min(max, len(payload)-tcp-off)
				chunk := make([]byte, h+tcp+sz)
				copy(chunk, p[:h+tcp])
				copy(chunk[h+tcp:], payload[tcp+off:tcp+off+sz])
				binary.BigEndian.PutUint16(chunk[4:], id)
				id++
				binary.BigEndian.PutUint32(chunk[h+4:], seq+uint32(off))
				if off > 0 {
					chunk[h+13] &^= 0x80
				}
				if off+sz < len(payload)-tcp {
					chunk[h+13] &^= 9
				}
				completeChecksums(chunk)
				t.SendIPv4(chunk)
				off += sz
			}
			return true
		}
	}
	completeChecksums(p)
	if len(p) <= 1280 {
		t.SendIPv4(p)
		return true
	}
	if frag&0x4000 != 0 {
		icmp := make([]byte, 8+min(len(p), h+8))
		icmp[0] = 3
		icmp[1] = 4
		binary.BigEndian.PutUint16(icmp[6:], 1280)
		copy(icmp[8:], original)
		binary.BigEndian.PutUint16(icmp[2:], sum16(icmp))
		g.enqueue(ethernet(0x0800, ipv4packet(gatewayIP, [4]byte(original[12:16]), 1, icmp), guestMAC))
		return true
	}
	max := (1280 - h) &^ 7
	for off := 0; off < len(payload); {
		sz := min(max, len(payload)-off)
		chunk := append(append([]byte(nil), p[:h]...), payload[off:off+sz]...)
		f := uint16(off / 8)
		if off+sz < len(payload) {
			f |= 0x2000
		}
		binary.BigEndian.PutUint16(chunk[6:], f)
		ipv4HeaderChecksum(chunk)
		t.SendIPv4(chunk)
		off += sz
	}
	return true
}
func ipv4HeaderChecksum(p []byte) {
	binary.BigEndian.PutUint16(p[2:], uint16(len(p)))
	binary.BigEndian.PutUint16(p[10:], 0)
	binary.BigEndian.PutUint16(p[10:], sum16(p[:int(p[0]&15)*4]))
}
func completeChecksums(p []byte) {
	ipv4HeaderChecksum(p)
	h := int(p[0]&15) * 4
	l := len(p) - h
	idx := 0
	switch p[9] {
	case 6:
		if l < 20 {
			return
		}
		idx = 16
	case 17:
		if l < 8 {
			return
		}
		idx = 6
	default:
		return
	}
	b := make([]byte, 12+l)
	copy(b, p[12:20])
	b[9] = p[9]
	binary.BigEndian.PutUint16(b[10:], uint16(l))
	p[h+idx], p[h+idx+1] = 0, 0
	copy(b[12:], p[h:])
	sum := sum16(b)
	if sum == 0 && p[9] == 17 {
		sum = 0xffff
	}
	binary.BigEndian.PutUint16(p[h+idx:], sum)
}
