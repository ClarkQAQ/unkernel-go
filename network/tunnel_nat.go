package network

import (
	"encoding/binary"
	"time"
)

// A guest can bind its Ethernet lease explicitly, or select it before a new
// subnet route arrives from Tailscale. Replies to just those flows must go
// back to the original address. Other inbound connections target tailscale0.
type tunnelFlow struct {
	peer          [4]byte
	proto         byte
	local, remote uint16
}
type tunnelFragment struct {
	peer  [4]byte
	proto byte
	id    uint16
}
type translations struct {
	flows     map[tunnelFlow]time.Time
	fragments map[tunnelFragment]time.Time
	swept     time.Time
}

func (t *translations) sweep(now time.Time) {
	if t.flows == nil {
		t.flows = make(map[tunnelFlow]time.Time)
		t.fragments = make(map[tunnelFragment]time.Time)
	}
	if now.Sub(t.swept) < time.Minute {
		return
	}
	t.swept = now
	for k, until := range t.flows {
		if !until.After(now) {
			delete(t.flows, k)
		}
	}
	for k, until := range t.fragments {
		if !until.After(now) {
			delete(t.fragments, k)
		}
	}
}
func flowID(p []byte, h int, inbound bool) (tunnelFlow, bool) {
	f := tunnelFlow{proto: p[9], peer: [4]byte(p[16:20])}
	if inbound {
		f.peer = [4]byte(p[12:16])
	}
	b := p[h:]
	switch p[9] {
	case 6, 17:
		if len(b) < 4 {
			return f, false
		}
		f.local, f.remote = binary.BigEndian.Uint16(b), binary.BigEndian.Uint16(b[2:])
		if inbound {
			f.local, f.remote = f.remote, f.local
		}
	case 1:
		if len(b) < 8 || b[0] != 8 && b[0] != 0 {
			return f, false
		}
		f.local = binary.BigEndian.Uint16(b[4:])
	default:
		return f, false
	}
	return f, true
}
func (g *Gateway) inboundTunnel(p []byte) {
	if len(p) < 20 || p[0]>>4 != 4 {
		return
	}
	h := int(p[0]&15) * 4
	n := int(binary.BigEndian.Uint16(p[2:]))
	if h < 20 || n < h || n > len(p) {
		return
	}
	p = p[:n]
	frag := binary.BigEndian.Uint16(p[6:])
	now := time.Now()
	g.mu.Lock()
	t := &g.translations
	t.sweep(now)
	var rewrite bool
	fk := tunnelFragment{peer: [4]byte(p[12:16]), proto: p[9], id: binary.BigEndian.Uint16(p[4:])}
	if frag&0x1fff == 0 {
		if id, ok := flowID(p, h, true); ok {
			expiry := t.flows[id]
			rewrite = expiry.After(now)
			if rewrite {
				t.flows[id] = now.Add(2 * time.Hour)
				if frag&0x2000 != 0 {
					t.fragments[fk] = now.Add(time.Minute)
				}
			}
		}
	}
	if frag&0x1fff != 0 {
		rewrite = t.fragments[fk].After(now)
	}
	g.mu.Unlock()
	// ethernet owns a copy, including when the tunnel recycles its slab.
	frame := ethernet(0x0800, p, guestMAC)
	if own := g.cfg.Tunnel.Address(); rewrite && own.Is4() && own.As4() == [4]byte(p[16:20]) {
		replaceIP(frame[14:], 16, guestIP)
	}
	g.enqueue(frame)
}
func (g *Gateway) outboundTunnel(p []byte, h int, tunnelIP [4]byte) bool {
	src := [4]byte(p[12:16])
	if src == tunnelIP {
		return true
	}
	if src != guestIP {
		return false
	}
	frag := binary.BigEndian.Uint16(p[6:])
	if frag&0x1fff == 0 {
		key, ok := flowID(p, h, false)
		if !ok {
			return false
		}
		g.mu.Lock()
		now := time.Now()
		g.translations.sweep(now)
		g.translations.flows[key] = now.Add(2 * time.Hour)
		g.mu.Unlock()
	}
	replaceIP(p, 12, tunnelIP)
	return true
}

// RFC 1624 updates transport pseudo-header checksums even for an incomplete
// fragment. UDP zero denotes an intentionally omitted IPv4 checksum.
func replaceIP(p []byte, at int, newIP [4]byte) {
	h := int(p[0]&15) * 4
	if binary.BigEndian.Uint16(p[6:])&0x1fff == 0 {
		i := 0
		switch p[9] {
		case 6:
			i = 16
		case 17:
			i = 6
		}
		if i != 0 && len(p) >= h+i+2 {
			old := binary.BigEndian.Uint16(p[h+i:])
			if old != 0 || p[9] == 6 {
				sum := uint32(^old)
				for j := 0; j < 4; j += 2 {
					sum += uint32(^binary.BigEndian.Uint16(p[at+j:])) + uint32(binary.BigEndian.Uint16(newIP[j:]))
				}
				for sum > 65535 {
					sum = (sum & 65535) + (sum >> 16)
				}
				s := ^uint16(sum)
				if s == 0 && p[9] == 17 {
					s = 65535
				}
				binary.BigEndian.PutUint16(p[h+i:], s)
			}
		}
	}
	copy(p[at:at+4], newIP[:])
	ipv4HeaderChecksum(p)
}
