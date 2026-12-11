package bluetooth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
	"strings"
	"sync"
)

type peripheral struct {
	id, name string
	rssi     int
	connect  func(context.Context) (*gattConnection, error)
}
type characteristic struct {
	uuid      string
	props     byte
	read      func(context.Context) ([]byte, error)
	write     func(context.Context, []byte, bool) error
	subscribe func(context.Context, func([]byte)) (func(), error)
}
type service struct {
	uuid  string
	chars []characteristic
}
type gattConnection struct {
	services []service
	close    func() error
}
type scanFunc func(context.Context, func(peripheral)) error

// OpenNative exposes the host's BLE central as an H4 LE controller. Scanning
// and opening native connections begin only when the Linux guest requests them.
func OpenNative() (io.ReadWriteCloser, error) { return openLE(nativeScan), nil }

type leController struct {
	stream   net.Conn
	ctx      context.Context
	cancel   context.CancelFunc
	sendMu   sync.Mutex
	mu       sync.Mutex
	scan     scanFunc
	stopScan context.CancelFunc
	epoch    uint64
	address  [6]byte
	peers    map[[6]byte]peripheral
	allow    map[[6]byte]bool
	links    map[uint16]*leLink
	next     uint16
	pending  context.CancelFunc
	attempt  uint64
}

type centralConn struct {
	net.Conn
	cancel context.CancelFunc
}

func (c *centralConn) Close() error { c.cancel(); return c.Conn.Close() }
func openLE(scan scanFunc) net.Conn {
	guest, host := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	l := &leController{stream: host, ctx: ctx, cancel: cancel, scan: scan, peers: map[[6]byte]peripheral{}, links: map[uint16]*leLink{}, allow: map[[6]byte]bool{}}
	rand.Read(l.address[:])
	l.address[5] |= 0xc0
	go l.loop()
	return &centralConn{guest, cancel}
}
func (l *leController) loop() {
	defer l.stream.Close()
	defer l.reset()
	defer l.cancel()
	for {
		pkt, e := readH4(l.stream)
		if e != nil {
			return
		}
		switch pkt[0] {
		case 1:
			l.command(binary.LittleEndian.Uint16(pkt[1:]), pkt[4:])
		case 2:
			l.acl(pkt)
		}
	}
}
func (l *leController) reset() {
	l.mu.Lock()
	if l.stopScan != nil {
		l.stopScan()
		l.stopScan = nil
	}
	l.epoch++
	if l.pending != nil {
		l.pending()
		l.pending = nil
	}
	l.attempt++
	links := l.links
	l.links = map[uint16]*leLink{}
	clear(l.allow)
	l.mu.Unlock()
	for _, link := range links {
		link.close()
	}
}
func u16(x uint16) []byte  { return []byte{byte(x), byte(x >> 8)} }
func word(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func join(parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	r := make([]byte, 0, n)
	for _, p := range parts {
		r = append(r, p...)
	}
	return r
}
func (l *leController) send(p []byte)                 { l.sendMu.Lock(); defer l.sendMu.Unlock(); l.stream.Write(p) }
func (l *leController) event(code byte, p []byte)     { l.send(join([]byte{4, code, byte(len(p))}, p)) }
func (l *leController) complete(op uint16, p ...byte) { l.event(14, join([]byte{1}, u16(op), p)) }
func (l *leController) status(op uint16, err byte)    { l.event(15, join([]byte{err, 1}, u16(op))) }
func (l *leController) command(op uint16, p []byte) {
	switch op {
	case 0x0c03:
		l.reset()
		l.complete(op, 0)
	case 0x0c01, 0x2001, 0x2005, 0x200b:
		l.complete(op, 0)
	case 0x1001:
		l.complete(op, 0, 8, 0, 0, 8, 0xf1, 5, 0, 0)
	case 0x1002:
		b := make([]byte, 65)
		for i, mask := range map[int]byte{0: 0x20, 2: 0x80, 5: 0xc0, 14: 0xa8, 15: 2, 25: 0x17, 26: 0xfc, 27: 0xa7, 28: 8} {
			b[i+1] = mask
		}
		l.complete(op, b...)
	case 0x1003:
		l.complete(op, 0, 0, 0, 0, 0, 0x60, 0, 0, 0)
	case 0x1005:
		l.complete(op, 0, 0, 0, 0, 0, 0, 0, 0)
	case 0x1009:
		l.complete(op, append([]byte{0}, l.address[:]...)...)
	case 0x2002:
		l.complete(op, 0, 251, 0, 16)
	case 0x2003:
		l.complete(op, make([]byte, 9)...)
	case 0x200c:
		if len(p) < 2 {
			l.complete(op, 0x12)
			return
		}
		l.complete(op, 0)
		l.scanning(p[0] != 0, p[1] != 0)
	case 0x200d:
		l.connect(op, p)
	case 0x200e:
		l.mu.Lock()
		if l.pending != nil {
			l.pending()
			l.pending = nil
			l.attempt++
		}
		l.mu.Unlock()
		l.complete(op, 0)
	case 0x200f:
		l.complete(op, 0, 16)
	case 0x2010:
		l.mu.Lock()
		clear(l.allow)
		l.mu.Unlock()
		l.complete(op, 0)
	case 0x2011, 0x2012:
		if len(p) < 7 {
			l.complete(op, 0x12)
			return
		}
		addr := [6]byte(p[1:7])
		l.mu.Lock()
		if op == 0x2011 {
			l.allow[addr] = true
		} else {
			delete(l.allow, addr)
		}
		l.mu.Unlock()
		l.complete(op, 0)
	case 0x2018:
		b := make([]byte, 9)
		rand.Read(b[1:])
		l.complete(op, b...)
	case 0x201c:
		l.complete(op, 0, 0x70, 0, 0, 0, 0, 0, 0, 0)
	case 0x0406, 0x041d, 0x2013, 0x2016:
		if len(p) < 2 {
			l.status(op, 0x12)
			return
		}
		handle := word(p) & 0xfff
		l.mu.Lock()
		link := l.links[handle]
		if op == 0x0406 {
			delete(l.links, handle)
		}
		l.mu.Unlock()
		if link == nil {
			l.status(op, 2)
			return
		}
		l.status(op, 0)
		switch op {
		case 0x0406:
			link.close()
			l.event(5, join([]byte{0}, u16(handle), []byte{0x16}))
		case 0x041d:
			l.event(12, join([]byte{0}, u16(handle), []byte{8, 0xff, 0xff, 0, 0}))
		case 0x2016:
			l.event(0x3e, join([]byte{4, 0}, u16(handle), make([]byte, 8)))
		case 0x2013:
			if len(p) >= 10 {
				l.event(0x3e, join([]byte{3, 0}, u16(handle), p[2:4], p[6:10]))
			}
		}
	default:
		l.complete(op, 1)
	}
}
func (l *leController) scanning(start, filterDuplicates bool) {
	l.mu.Lock()
	if l.stopScan != nil {
		l.stopScan()
		l.stopScan = nil
	}
	l.epoch++
	epoch := l.epoch
	if !start {
		l.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(l.ctx)
	l.stopScan = cancel
	l.mu.Unlock()
	go func() {
		seen := map[[6]byte]bool{}
		e := l.scan(ctx, func(p peripheral) {
			h := sha256.Sum256([]byte(p.id))
			addr := [6]byte(h[:6])
			addr[5] |= 0xc0
			l.mu.Lock()
			if l.epoch != epoch {
				l.mu.Unlock()
				return
			}
			l.peers[addr] = p
			if seen[addr] && filterDuplicates {
				l.mu.Unlock()
				return
			}
			seen[addr] = true
			l.mu.Unlock()
			adv := []byte{2, 1, 6}
			if p.name != "" {
				name := []byte(p.name)
				name = name[:min(26, len(name))]
				adv = append(adv, byte(1+len(name)), 9)
				adv = append(adv, name...)
			}
			l.event(0x3e, join([]byte{2, 1, 0, 1}, addr[:], []byte{byte(len(adv))}, adv, []byte{byte(int8(max(-127, min(127, p.rssi))))}))
		})
		if e != nil && ctx.Err() == nil {
			l.event(0x10, []byte{1})
		}
	}()
}
func (l *leController) connect(op uint16, p []byte) {
	if len(p) < 25 {
		l.status(op, 0x12)
		return
	}
	addr := [6]byte(p[6:12])
	l.mu.Lock()
	if l.pending != nil {
		l.mu.Unlock()
		l.status(op, 0x0c)
		return
	}
	if p[4]&1 != 0 {
		for k := range l.allow {
			if _, ok := l.peers[k]; ok {
				addr = k
				break
			}
		}
	}
	dev, ok := l.peers[addr]
	ctx, cancel := context.WithCancel(l.ctx)
	l.pending = cancel
	l.attempt++
	attempt := l.attempt
	l.mu.Unlock()
	l.status(op, 0)
	params := join(p[13:15], p[17:21], []byte{0})
	go func() {
		var c *gattConnection
		var err error
		if ok {
			c, err = dev.connect(ctx)
		}
		l.mu.Lock()
		if l.attempt != attempt || ctx.Err() != nil {
			l.mu.Unlock()
			if c != nil {
				c.close()
			}
			return
		}
		l.pending = nil
		handle := uint16(0)
		status := byte(0x3e)
		if c != nil && err == nil {
			for {
				l.next = l.next%0xeff + 1
				if l.links[l.next] == nil {
					break
				}
			}
			handle = l.next
			l.links[handle] = newLink(l, handle, c, cancel)
			status = 0
		} else {
			cancel()
		}
		l.mu.Unlock()
		l.event(0x3e, join([]byte{1, status}, u16(handle), []byte{0, 1}, addr[:], params))
	}()
}
func uuidBytes(s string) []byte {
	s = strings.ToLower(strings.ReplaceAll(s, "-", ""))
	if len(s) == 32 && s[:4] == "0000" && s[8:] == "00001000800000805f9b34fb" {
		s = s[4:8]
	}
	b, e := hex.DecodeString(s)
	if e != nil {
		return nil
	}
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return b
}
