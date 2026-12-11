// Package serial connects native system serial ports to guest ttyACM devices.
package serial

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/tetratelabs/wazero/api"
	native "go.bug.st/serial"
)

func Ports() ([]string, error) { return native.GetPortsList() }

type Controller struct {
	slots []*port
	raise func(uint32)
}
type port struct {
	path           string
	mu             sync.Mutex
	conn           native.Port
	mode           native.Mode
	input          bytes.Buffer
	events, levels uint32
	changed        chan struct{}
	quit           chan struct{}
	tx             chan []byte
	out            int
}

func New(paths []string) (*Controller, error) {
	if len(paths) < 1 || len(paths) > 4 {
		return nil, errors.New("kwserial needs one to four port paths")
	}
	c := new(Controller)
	for _, p := range paths {
		c.slots = append(c.slots, &port{path: p, mode: native.Mode{BaudRate: 9600, DataBits: 8}, changed: make(chan struct{}, 1)})
	}
	return c, nil
}

type State struct {
	Ports int   `json:"ports"`
	Open  []int `json:"open"`
}

func (c *Controller) Snapshot() State {
	s := State{Ports: len(c.slots), Open: []int{}}
	for i, p := range c.slots {
		p.mu.Lock()
		if p.conn != nil {
			s.Open = append(s.Open, i)
		}
		p.mu.Unlock()
	}
	return s
}
func (c *Controller) Restore(s State) error {
	if s.Ports != len(c.slots) {
		return errors.New("serial port count mismatch")
	}
	for _, i := range s.Open {
		if i < 0 || i >= len(c.slots) {
			return errors.New("invalid open serial port")
		}
		p := c.slots[i]
		p.mu.Lock()
		p.events |= 1 << 12
		p.mu.Unlock()
	}
	return nil
}
func (c *Controller) SetIRQ(fn func(uint32)) {
	c.raise = fn
	for _, p := range c.slots {
		p.mu.Lock()
		pending := p.events != 0
		p.mu.Unlock()
		if pending {
			c.irq()
			break
		}
	}
}
func (c *Controller) irq() {
	if c.raise != nil {
		c.raise(12)
	}
}
func (c *Controller) open(p *port) error {
	if p.conn != nil {
		return nil
	}
	f, e := native.Open(p.path, &p.mode)
	if e != nil {
		return e
	}
	p.conn = f
	p.quit = make(chan struct{})
	p.tx = make(chan []byte, 256)
	p.out = 0
	p.events = 0
	p.levels = 0
	p.input.Reset()
	q, tx := p.quit, p.tx
	refresh := func() {
		s, e := f.GetModemStatusBits()
		if e != nil {
			return
		}
		var v uint32
		for i, b := range []bool{s.CTS, s.DSR, s.DCD, s.RI} {
			if b {
				v |= 1 << i
			}
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if f == p.conn && v != p.levels {
			p.levels = v
			p.events |= 1 << 11
			c.irq()
		}
	}
	go func() {
		b := make([]byte, 4096)
		for {
			n, e := f.Read(b)
			p.mu.Lock()
			if p.conn != f {
				p.mu.Unlock()
				return
			}
			for e == nil && p.input.Len()+n > 65536 {
				p.mu.Unlock()
				select {
				case <-q:
					return
				case <-p.changed:
				}
				p.mu.Lock()
				if p.conn != f {
					p.mu.Unlock()
					return
				}
			}
			if n > 0 {
				p.input.Write(b[:n])
				p.events |= 1 << 8
				c.irq()
			}
			if e != nil {
				c.hangup(p)
				p.mu.Unlock()
				return
			}
			p.mu.Unlock()
		}
	}()
	go func() {
		t := time.NewTicker(75 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-q:
				return
			case <-t.C:
				refresh()
			case b := <-tx:
				n, e := f.Write(b)
				p.mu.Lock()
				if p.conn != f {
					p.mu.Unlock()
					return
				}
				p.out -= len(b)
				if e != nil || n != len(b) {
					c.hangup(p)
					p.mu.Unlock()
					return
				}
				p.events |= 1 << 9
				c.irq()
				p.mu.Unlock()
			}
		}
	}()
	return nil
}
func (c *Controller) hangup(p *port) {
	if p.conn != nil {
		f := p.conn
		p.conn = nil
		close(p.quit)
		p.out = 0
		p.input.Reset()
		_ = f.Close()
	}
	p.events |= 1 << 12
	c.irq()
}
func (c *Controller) Close() error {
	for _, p := range c.slots {
		p.mu.Lock()
		if p.conn != nil {
			c.hangup(p)
		}
		p.mu.Unlock()
	}
	return nil
}
func neg(n int64) uint64 { return uint64(-n) }
func (c *Controller) Call(_ context.Context, name string, m api.Memory, a []uint64) (uint64, bool) {
	const prefix = "wasm_driver_serial_"
	if len(name) < len(prefix) || name[:len(prefix)] != prefix {
		return 0, false
	}
	op := name[len(prefix):]
	if op == "init" {
		return uint64(len(c.slots)), true
	}
	if len(a) == 0 || a[0] >= uint64(len(c.slots)) {
		return neg(19), true
	}
	p := c.slots[a[0]]
	p.mu.Lock()
	defer p.mu.Unlock()
	switch op {
	case "open":
		if c.open(p) != nil {
			return neg(19), true
		}
	case "close":
		if p.conn != nil {
			c.hangup(p)
			p.events = 0
		}
	case "config":
		v := a[2]
		if a[1] > 0 {
			p.mode.BaudRate = int(a[1])
		}
		p.mode.DataBits = int(v & 15)
		if p.mode.DataBits < 5 || p.mode.DataBits > 8 {
			p.mode.DataBits = 8
		}
		p.mode.StopBits = native.OneStopBit
		if v&16 != 0 {
			p.mode.StopBits = native.TwoStopBits
		}
		p.mode.Parity = native.NoParity
		switch (v >> 5) & 3 {
		case 1:
			p.mode.Parity = native.OddParity
		case 2:
			p.mode.Parity = native.EvenParity
		}
		if p.conn != nil && p.conn.SetMode(&p.mode) != nil {
			c.hangup(p)
		}
	case "set_signals":
		if p.conn != nil {
			_ = p.conn.SetDTR(a[1]&1 != 0)
			_ = p.conn.SetRTS(a[1]&2 != 0)
			if a[1]&4 != 0 {
				_ = p.conn.Break(0)
			}
		}
	case "status":
		v := p.events | p.levels
		p.events = 0
		if p.path != "" {
			v |= 16
		}
		if p.out == 0 {
			v |= 32
		}
		return uint64(v), true
	case "read", "write":
		b, ok := m.Read(uint32(a[1]), uint32(a[2]))
		if !ok {
			return neg(14), true
		}
		if op == "read" {
			n, e := p.input.Read(b)
			if e != nil && e != io.EOF {
				return neg(5), true
			}
			select {
			case p.changed <- struct{}{}:
			default:
			}
			return uint64(n), true
		}
		if p.conn == nil {
			return uint64(len(b)), true
		}
		n := min(len(b), 4096-p.out)
		if n == 0 {
			return 0, true
		}
		select {
		case p.tx <- bytes.Clone(b[:n]):
			p.out += n
			return uint64(n), true
		default:
			return 0, true
		}
	default:
		return neg(38), true
	}
	return 0, true
}
