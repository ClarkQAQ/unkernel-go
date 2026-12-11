// Package usb serves unkernel's virtual USB host controller and attaches native devices.
package usb

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/tetratelabs/wazero/api"
	"math"
	"sync"
)

type Packet struct {
	Offset, Length, Actual int
	Status                 int32
}
type Transfer struct {
	Endpoint, Type, Flags byte
	MaxPacket             uint32
	Setup                 [8]byte
	Data                  []byte
	Packets               []Packet
}

func (t *Transfer) in() bool {
	if t.Type == 0 {
		return t.Setup[0]&128 != 0
	}
	return t.Endpoint&128 != 0
}

type Backend interface {
	// Speed returns the Linux usb_device_speed number (1 low, 2 full, 3 high, 5 SuperSpeed).
	Speed() uint32
	Transfer(context.Context, *Transfer) (int, error)
	Reset(context.Context) error
	Close() error
}
type StatusError int32

func (e StatusError) Error() string { return fmt.Sprintf("USB transfer status %d", int32(e)) }

const (
	disconnected StatusError = -108
	invalid      StatusError = -22
	protocol     StatusError = -71
)

type port struct {
	backend Backend
	events  uint32
	ctx     context.Context
	cancel  context.CancelFunc
	tail    map[byte]chan struct{}
	wg      sync.WaitGroup
}
type request struct {
	*Transfer
	id       uint32
	slot     int
	port     *port
	ctx      context.Context
	cancel   context.CancelFunc
	segments []segment
	iso      uint64
	actual   int
	status   int32
	done     bool
}
type segment struct {
	addr uint64
	n    uint32
}
type Controller struct {
	probed   bool
	mu       sync.Mutex
	ports    []*port
	changes  uint32
	requests map[uint32]*request
	done     []*request
	raise    func(uint32)
	closed   bool
}

func New(ports int) (*Controller, error) {
	if ports < 1 || ports > 8 {
		return nil, errors.New("USB supports 1 to 8 ports")
	}
	c := &Controller{ports: make([]*port, ports), requests: map[uint32]*request{}}
	for i := range c.ports {
		c.ports[i] = &port{}
	}
	return c, nil
}
func (c *Controller) SetIRQ(f func(uint32)) {
	c.mu.Lock()
	c.raise = f
	pending := c.changes != 0 || len(c.done) != 0
	c.mu.Unlock()
	if pending && f != nil {
		f(13)
	}
}
func (c *Controller) wake() {
	c.mu.Lock()
	cb := c.raise
	c.mu.Unlock()
	if cb != nil {
		cb(13)
	}
}
func (c *Controller) Attach(slot int, b Backend) error {
	if b == nil {
		return errors.New("nil USB backend")
	}
	c.mu.Lock()
	if c.closed || slot < 0 || slot >= len(c.ports) || c.ports[slot].backend != nil {
		c.mu.Unlock()
		return errors.New("USB port unavailable")
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &port{backend: b, ctx: ctx, cancel: cancel, events: 256, tail: map[byte]chan struct{}{}}
	c.ports[slot] = p
	if device, ok := b.(*native); ok {
		device.watchDisconnect(func() { go c.detach(slot, p) })
	}
	c.changes |= 1 << slot
	c.mu.Unlock()
	c.wake()
	return nil
}
func (c *Controller) Detach(slot int) error { return c.detach(slot, nil) }
func (c *Controller) detach(slot int, expected *port) error {
	c.mu.Lock()
	if slot < 0 || slot >= len(c.ports) {
		c.mu.Unlock()
		return invalid
	}
	p := c.ports[slot]
	if p.backend == nil || (expected != nil && expected != p) {
		c.mu.Unlock()
		return nil
	}
	c.ports[slot] = &port{events: 256}
	c.changes |= 1 << slot
	p.cancel()
	for _, r := range c.requests {
		if r.port == p {
			r.status = int32(disconnected)
			r.actual = 0
			if !r.done {
				r.done = true
				c.done = append(c.done, r)
			}
		}
	}
	c.mu.Unlock()
	c.wake()
	p.wg.Wait()
	return p.backend.Close()
}
func (c *Controller) Close() error {
	c.mu.Lock()
	c.closed = true
	c.raise = nil
	c.mu.Unlock()
	var err error
	for i := range c.ports {
		err = errors.Join(err, c.Detach(i))
	}
	return err
}
func neg(n int32) uint64 { return uint64(int64(n)) }
func mem(m api.Memory, addr, n uint64) []byte {
	if m == nil || addr > math.MaxUint32 || n > math.MaxUint32 {
		return nil
	}
	data, ok := m.Read(uint32(addr), uint32(n))
	if !ok {
		return nil
	}
	return data
}
func (c *Controller) Call(_ context.Context, name string, m api.Memory, a []uint64) (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch name {
	case "wasm_driver_usb_init":
		c.probed = true
		return uint64(len(c.ports)), true
	case "wasm_driver_usb_changed":
		v := c.changes
		c.changes = 0
		return uint64(v), true
	case "wasm_driver_usb_port":
		if a[0] >= uint64(len(c.ports)) {
			return 0, true
		}
		p := c.ports[a[0]]
		v := p.events
		p.events = 0
		if p.backend != nil {
			v |= 1 | p.backend.Speed()<<1
		}
		return uint64(v), true
	case "wasm_driver_usb_port_op":
		if a[0] >= uint64(len(c.ports)) || c.ports[a[0]].backend == nil {
			return neg(-19), true
		}
		if a[1] != 1 {
			return neg(-22), true
		}
		slot := int(a[0])
		p := c.ports[slot]
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			e := p.backend.Reset(p.ctx)
			c.mu.Lock()
			if c.ports[slot] == p {
				p.events |= 512
				c.changes |= 1 << slot
			}
			c.mu.Unlock()
			if e != nil && errors.Is(e, disconnected) {
				go c.detach(slot, p)
			}
			c.wake()
		}()
		return 0, true
	case "wasm_driver_usb_submit":
		return c.submit(m, a[0]), true
	case "wasm_driver_usb_cancel":
		id := uint32(a[0])
		if r := c.requests[id]; r != nil {
			delete(c.requests, id)
			r.cancel()
			for i, d := range c.done {
				if d == r {
					c.done = append(c.done[:i], c.done[i+1:]...)
					break
				}
			}
		}
		return 0, true
	case "wasm_driver_usb_reap":
		return c.reap(m, a[0], a[1]), true
	default:
		return 0, false
	}
}
func (c *Controller) submit(m api.Memory, addr uint64) uint64 {
	b := mem(m, addr, 48)
	if b == nil {
		return neg(-14)
	}
	le := binary.LittleEndian
	id := le.Uint32(b)
	slot := int(b[4])
	if slot >= len(c.ports) || c.ports[slot].backend == nil {
		return neg(-19)
	}
	if c.requests[id] != nil || b[6] > 3 {
		return neg(-22)
	}
	length, nseg := le.Uint32(b[8:]), le.Uint32(b[12:])
	if length > m.Size() && m.Size() != 0 {
		return neg(-22)
	}
	t := &Transfer{Endpoint: b[5], Type: b[6], Flags: b[7], MaxPacket: le.Uint32(b[16:])}
	r := &request{Transfer: t, id: id, slot: slot, port: c.ports[slot]}
	if t.Type == 0 {
		setup := mem(m, le.Uint64(b[32:]), 8)
		if setup == nil {
			return neg(-14)
		}
		copy(t.Setup[:], setup)
	}
	records := mem(m, addr+48, uint64(nseg)*16)
	if records == nil && nseg != 0 {
		return neg(-14)
	}
	var total uint64
	for i := uint32(0); i < nseg; i++ {
		at := int(i) * 16
		seg := segment{le.Uint64(records[at:]), le.Uint32(records[at+8:])}
		if mem(m, seg.addr, uint64(seg.n)) == nil && seg.n != 0 {
			return neg(-14)
		}
		total += uint64(seg.n)
		r.segments = append(r.segments, seg)
	}
	if uint64(length) > total {
		return neg(-22)
	}
	if t.Type == 1 {
		count := le.Uint32(b[24:])
		r.iso = le.Uint64(b[40:])
		info := mem(m, r.iso, uint64(count)*16)
		if info == nil && count > 0 {
			return neg(-14)
		}
		for i := uint32(0); i < count; i++ {
			off := int(i) * 16
			pkt := Packet{Offset: int(le.Uint32(info[off:])), Length: int(le.Uint32(info[off+4:]))}
			if pkt.Offset > int(length) || pkt.Length > int(length)-pkt.Offset {
				return neg(-22)
			}
			t.Packets = append(t.Packets, pkt)
		}
	}
	t.Data = make([]byte, length)
	if !t.in() {
		at := 0
		for _, seg := range r.segments {
			at += copy(t.Data[at:], mem(m, seg.addr, uint64(seg.n)))
			if at == len(t.Data) {
				break
			}
		}
	}
	r.ctx, r.cancel = context.WithCancel(r.port.ctx)
	c.requests[id] = r
	key := t.Endpoint
	if t.Type == 0 {
		key = 0
	}
	head := r.port.tail[key]
	tail := make(chan struct{})
	r.port.tail[key] = tail
	r.port.wg.Add(1)
	go c.work(r, head, tail)
	return 0
}
func (c *Controller) work(r *request, head, tail chan struct{}) {
	defer r.port.wg.Done()
	defer close(tail)
	if head != nil {
		select {
		case <-head:
		case <-r.ctx.Done():
			return
		}
	}
	if r.ctx.Err() != nil {
		return
	}
	actual, e := r.port.backend.Transfer(r.ctx, r.Transfer)
	status := int32(0)
	if e != nil {
		var se StatusError
		if errors.As(e, &se) {
			status = int32(se)
		} else {
			status = int32(protocol)
		}
	} else if r.Flags&2 != 0 && actual < len(r.Data) {
		status = -121
	}
	c.mu.Lock()
	if c.requests[r.id] != r || r.done {
		c.mu.Unlock()
		return
	}
	r.status = status
	r.actual = max(0, min(actual, len(r.Data)))
	r.done = true
	c.done = append(c.done, r)
	c.mu.Unlock()
	c.wake()
	if errors.Is(e, disconnected) {
		go c.detach(r.slot, r.port)
	}
}
func (r *request) scatter(m api.Memory, off int, b []byte) {
	for _, s := range r.segments {
		if len(b) == 0 {
			return
		}
		if off >= int(s.n) {
			off -= int(s.n)
			continue
		}
		k := min(len(b), int(s.n)-off)
		copy(mem(m, s.addr+uint64(off), uint64(k)), b[:k])
		b = b[k:]
		off = 0
	}
}
func (c *Controller) reap(m api.Memory, addr, maxCount uint64) uint64 {
	n := min(maxCount, uint64(len(c.done)))
	if n == 0 {
		return 0
	}
	b := mem(m, addr, n*16)
	if b == nil {
		return neg(-14)
	}
	le := binary.LittleEndian
	for i, r := range c.done[:n] {
		actual, failed := r.actual, 0
		if r.status != int32(disconnected) && r.Type == 1 && len(r.Packets) > 0 {
			actual = 0
			ps := mem(m, r.iso, uint64(len(r.Packets))*16)
			if ps == nil {
				return neg(-14)
			}
			for j, p := range r.Packets {
				k := min(max(0, p.Actual), p.Length)
				if r.in() {
					r.scatter(m, p.Offset, r.Data[p.Offset:p.Offset+k])
				}
				actual += k
				if p.Status != 0 {
					failed++
				}
				le.PutUint32(ps[j*16+8:], uint32(k))
				le.PutUint32(ps[j*16+12:], uint32(p.Status))
			}
		} else if r.in() && actual > 0 {
			r.scatter(m, 0, r.Data[:actual])
		}
		le.PutUint32(b[i*16:], r.id)
		le.PutUint32(b[i*16+4:], uint32(r.status))
		le.PutUint32(b[i*16+8:], uint32(actual))
		le.PutUint32(b[i*16+12:], uint32(failed))
		r.cancel()
		delete(c.requests, r.id)
	}
	clear(c.done[:n])
	c.done = c.done[n:]
	return n
}
