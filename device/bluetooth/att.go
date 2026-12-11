package bluetooth

import (
	"bytes"
	"context"
	"sync"
)

type attr struct {
	handle, end uint16
	uuid, value []byte
	ch          *characteristic
	cccd        *characteristic
	valueHandle uint16
}
type leLink struct {
	host         *leController
	handle       uint16
	conn         *gattConnection
	cancel       context.CancelFunc
	ctx          context.Context
	mu           sync.Mutex
	mtu          int
	attrs        []attr
	subs         map[uint16]func()
	cc           map[uint16]uint16
	partial      []byte
	cid          uint16
	expected     int
	prepared     uint16
	preparedData []byte
}

func newLink(host *leController, h uint16, c *gattConnection, stop context.CancelFunc) *leLink {
	ctx, cancel := context.WithCancel(host.ctx)
	l := &leLink{host: host, handle: h, conn: c, ctx: ctx, cancel: func() { stop(); cancel() }, mtu: 23, subs: map[uint16]func(){}, cc: map[uint16]uint16{}}
	add := func(a attr) uint16 {
		a.handle = uint16(len(l.attrs) + 1)
		a.end = a.handle
		l.attrs = append(l.attrs, a)
		return a.handle
	}
	for i := range c.services {
		s := &c.services[i]
		uuid := uuidBytes(s.uuid)
		if len(uuid) != 2 && len(uuid) != 16 {
			continue
		}
		start := add(attr{uuid: u16(0x2800), value: uuid})
		for j := range s.chars {
			ch := &s.chars[j]
			uuid := uuidBytes(ch.uuid)
			if len(uuid) != 2 && len(uuid) != 16 {
				continue
			}
			next := uint16(len(l.attrs) + 2)
			add(attr{uuid: u16(0x2803), value: join([]byte{ch.props}, u16(next), uuid)})
			add(attr{uuid: uuid, ch: ch})
			if ch.props&0x30 != 0 && ch.subscribe != nil {
				add(attr{uuid: u16(0x2902), cccd: ch, valueHandle: next})
			}
		}
		l.attrs[start-1].end = uint16(len(l.attrs))
	}
	return l
}
func (l *leLink) close() {
	l.cancel()
	l.mu.Lock()
	s := l.subs
	l.subs = map[uint16]func(){}
	l.mu.Unlock()
	for _, cancel := range s {
		cancel()
	}
	l.conn.close()
}
func (l *leController) acl(p []byte) {
	if len(p) < 5 {
		return
	}
	flags := word(p[1:])
	h := flags & 0xfff
	l.mu.Lock()
	link := l.links[h]
	l.mu.Unlock()
	if link == nil {
		return
	}
	l.event(0x13, join([]byte{1}, u16(h), []byte{1, 0}))
	data := p[5:]
	if (flags>>12)&3 != 1 {
		if len(data) < 4 {
			return
		}
		link.expected = int(word(data))
		link.cid = word(data[2:])
		link.partial = nil
		data = data[4:]
	}
	if link.expected <= 0 || len(link.partial)+len(data) > link.expected {
		link.partial = nil
		link.expected = 0
		return
	}
	link.partial = append(link.partial, data...)
	if len(link.partial) == link.expected {
		b := link.partial
		link.partial = nil
		link.expected = 0
		switch link.cid {
		case 4:
			link.att(b)
		case 6:
			if len(b) > 0 && b[0] != 5 {
				link.send(6, []byte{5, 5})
			}
		case 5:
			if len(b) >= 4 && b[0]&1 == 0 {
				link.send(5, []byte{1, b[1], 2, 0, 0, 0})
			}
		}
	}
}
func (l *leLink) send(cid uint16, p []byte) {
	b := join(u16(uint16(len(p))), u16(cid), p)
	pb := uint16(2)
	for len(b) > 0 {
		k := min(251, len(b))
		l.host.send(join([]byte{2}, u16(l.handle|pb<<12), u16(uint16(k)), b[:k]))
		b = b[k:]
		pb = 1
	}
}
func (l *leLink) err(op byte, h uint16, code byte) {
	l.send(4, join([]byte{1, op}, u16(h), []byte{code}))
}
func (l *leLink) read(a *attr) ([]byte, byte) {
	if a.cccd != nil {
		l.mu.Lock()
		v := l.cc[a.handle]
		l.mu.Unlock()
		return u16(v), 0
	}
	if a.ch == nil {
		return a.value, 0
	}
	if a.ch.read == nil || a.ch.props&2 == 0 {
		return nil, 2
	}
	b, e := a.ch.read(l.ctx)
	if e != nil {
		return nil, 14
	}
	return b, 0
}
func (l *leLink) write(a *attr, b []byte, ack bool) byte {
	if a.cccd != nil {
		if len(b) != 2 {
			return 13
		}
		val := word(b)
		if val > 2 {
			return 19
		}
		l.mu.Lock()
		old := l.subs[a.handle]
		delete(l.subs, a.handle)
		delete(l.cc, a.handle)
		l.mu.Unlock()
		if old != nil {
			old()
		}
		if val == 0 {
			return 0
		}
		cancel, e := a.cccd.subscribe(l.ctx, func(data []byte) {
			if l.ctx.Err() != nil {
				return
			}
			l.mu.Lock()
			mtu := l.mtu
			l.mu.Unlock()
			op := byte(27)
			if val == 2 {
				op = 29
			}
			l.send(4, join([]byte{op}, u16(a.valueHandle), data[:min(len(data), mtu-3)]))
		})
		if e != nil {
			return 14
		}
		l.mu.Lock()
		l.subs[a.handle] = cancel
		l.cc[a.handle] = val
		l.mu.Unlock()
		return 0
	}
	if a.ch == nil || a.ch.write == nil {
		return 3
	}
	if ack && a.ch.props&8 == 0 || !ack && a.ch.props&4 == 0 {
		return 3
	}
	if e := a.ch.write(l.ctx, b, ack); e != nil {
		return 14
	}
	return 0
}
func (l *leLink) att(p []byte) {
	if len(p) == 0 {
		return
	}
	op := p[0]
	l.mu.Lock()
	mtu := l.mtu
	l.mu.Unlock()
	if op == 2 && len(p) == 3 {
		l.mu.Lock()
		l.mtu = max(23, min(247, int(word(p[1:]))))
		l.mu.Unlock()
		l.send(4, []byte{3, 247, 0})
		return
	}
	if op == 30 {
		return
	}
	if op == 24 {
		if len(p) != 2 {
			l.err(op, 0, 4)
			return
		}
		if p[1] == 1 && l.prepared != 0 {
			if code := l.write(&l.attrs[l.prepared-1], l.preparedData, true); code != 0 {
				l.err(op, l.prepared, code)
				return
			}
		}
		l.prepared = 0
		l.preparedData = nil
		l.send(4, []byte{25})
		return
	}
	if len(p) < 3 {
		l.err(op, 0, 4)
		return
	}
	h := word(p[1:])
	if h == 0 || int(h) > len(l.attrs) {
		if op != 0x52 {
			l.err(op, h, 1)
		}
		return
	}
	a := &l.attrs[h-1]
	switch op {
	case 4, 6, 8, 16:
		if len(p) < 5 {
			l.err(op, h, 4)
			return
		}
		end := min(int(word(p[3:])), len(l.attrs))
		if end < int(h) {
			l.err(op, h, 1)
			return
		}
		b := []byte{op + 1}
		itemLen := 0
		if op != 6 {
			b = append(b, 0)
		}
		for i := int(h) - 1; i < end; i++ {
			a := &l.attrs[i]
			var item []byte
			switch op {
			case 4:
				item = join(u16(a.handle), a.uuid)
			case 6:
				if len(p) < 7 || !bytes.Equal(a.uuid, p[5:7]) || !bytes.Equal(a.value, p[7:]) {
					continue
				}
				item = join(u16(a.handle), u16(a.end))
			case 8:
				if !bytes.Equal(a.uuid, p[5:]) {
					continue
				}
				v, code := l.read(a)
				if code != 0 {
					if itemLen == 0 {
						l.err(op, a.handle, code)
						return
					}
					break
				}
				item = join(u16(a.handle), v[:min(len(v), mtu-4)])
			case 16:
				if !bytes.Equal(p[5:], u16(0x2800)) && !bytes.Equal(p[5:], u16(0x2801)) {
					l.err(op, h, 16)
					return
				}
				if !bytes.Equal(a.uuid, p[5:]) {
					continue
				}
				item = join(u16(a.handle), u16(a.end), a.value)
			}
			if len(item) == 0 || itemLen != 0 && itemLen != len(item) || len(b)+len(item) > mtu {
				break
			}
			itemLen = len(item)
			b = append(b, item...)
		}
		if itemLen == 0 {
			l.err(op, h, 10)
			return
		}
		if op == 4 {
			b[1] = 1
			if itemLen == 18 {
				b[1] = 2
			}
		} else if op != 6 {
			b[1] = byte(itemLen)
		}
		l.send(4, b)
	case 10, 12:
		offset := 0
		if op == 12 {
			if len(p) != 5 {
				l.err(op, h, 4)
				return
			}
			offset = int(word(p[3:]))
		}
		v, code := l.read(a)
		if code != 0 {
			l.err(op, h, code)
			return
		}
		if offset > len(v) {
			l.err(op, h, 7)
			return
		}
		l.send(4, join([]byte{op + 1}, v[offset:min(len(v), offset+mtu-1)]))
	case 18, 0x52:
		code := l.write(a, p[3:], op == 18)
		if op == 18 {
			if code != 0 {
				l.err(op, h, code)
			} else {
				l.send(4, []byte{19})
			}
		}
	case 22:
		if len(p) < 5 {
			l.err(op, h, 4)
			return
		}
		if l.prepared != 0 && l.prepared != h {
			l.err(op, h, 9)
			return
		}
		if int(word(p[3:])) != len(l.preparedData) {
			l.err(op, h, 7)
			return
		}
		if len(l.preparedData)+len(p)-5 > 512 {
			l.err(op, h, 13)
			return
		}
		l.prepared = h
		l.preparedData = append(l.preparedData, p[5:]...)
		l.send(4, join([]byte{23}, p[1:]))
	default:
		l.err(op, h, 6)
	}
}
