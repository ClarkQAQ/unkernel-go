// Package bluetooth connects the Linux guest HCI transport to H4 controllers.
package bluetooth

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"github.com/tetratelabs/wazero/api"
	"go.bug.st/serial"
	"io"
	"math"
	"sync"
)

const (
	BusVirtual byte = 0
	BusUSB     byte = 1
	BusUART    byte = 3
)

func OpenSerial(path string, baud int) (io.ReadWriteCloser, error) {
	return serial.Open(path, &serial.Mode{BaudRate: baud, DataBits: 8, StopBits: serial.OneStopBit})
}

type attachment struct {
	stream io.ReadWriteCloser
	bus    byte
	tx     chan []byte
	done   chan struct{}
}
type Device struct {
	mu                      sync.Mutex
	cond                    *sync.Cond
	current                 *attachment
	id, last                uint16
	rx                      [][]byte
	events                  uint32
	blocked, probed, closed bool
	txCount                 int
	raise                   func(uint32)
	wg                      sync.WaitGroup
}

func New() *Device { d := &Device{}; d.cond = sync.NewCond(&d.mu); return d }
func (d *Device) SetIRQ(cb func(uint32)) {
	d.mu.Lock()
	d.raise = cb
	ready := d.events != 0
	d.mu.Unlock()
	if cb != nil && ready {
		cb(14)
	}
}
func (d *Device) wake() {
	d.mu.Lock()
	cb := d.raise
	d.mu.Unlock()
	if cb != nil {
		cb(14)
	}
}
func (d *Device) next() {
	d.last++
	if d.last == 0 {
		d.last = 1
	}
	d.id = d.last
}
func (d *Device) Attach(s io.ReadWriteCloser, bus byte) error {
	if s == nil {
		return errors.New("nil Bluetooth transport")
	}
	d.mu.Lock()
	if d.closed || d.current != nil {
		d.mu.Unlock()
		return errors.New("Bluetooth transport unavailable")
	}
	a := &attachment{stream: s, bus: bus, tx: make(chan []byte, 64), done: make(chan struct{})}
	d.current = a
	d.next()
	d.events = 4
	d.rx = nil
	d.txCount = 0
	d.blocked = false
	d.wg.Add(2)
	d.mu.Unlock()
	go d.reader(a)
	go d.writer(a)
	d.wake()
	return nil
}
func (d *Device) remove(a *attachment) error {
	d.mu.Lock()
	if a == nil || d.current != a {
		d.mu.Unlock()
		return nil
	}
	d.current = nil
	d.id = 0
	d.events = 4
	d.rx = nil
	d.txCount = 0
	d.blocked = false
	close(a.done)
	d.cond.Broadcast()
	d.mu.Unlock()
	e := a.stream.Close()
	d.wake()
	return e
}
func (d *Device) Detach() error { d.mu.Lock(); a := d.current; d.mu.Unlock(); return d.remove(a) }
func (d *Device) Close() error {
	d.mu.Lock()
	d.closed = true
	d.raise = nil
	a := d.current
	d.mu.Unlock()
	e := d.remove(a)
	d.wg.Wait()
	return e
}
func readH4(stream io.Reader) ([]byte, error) {
	var h [5]byte
	if _, e := io.ReadFull(stream, h[:1]); e != nil {
		return nil, e
	}
	var header int
	switch h[0] {
	case 1, 3:
		header = 3
	case 2, 5:
		header = 4
	case 4:
		header = 2
	default:
		return nil, errors.New("invalid H4 packet type")
	}
	if _, e := io.ReadFull(stream, h[1:1+header]); e != nil {
		return nil, e
	}
	n := int(h[header])
	if h[0] == 2 || h[0] == 5 {
		n = int(binary.LittleEndian.Uint16(h[3:]))
		if h[0] == 5 {
			n &= 0x3fff
		}
	}
	p := make([]byte, 1+header+n)
	copy(p, h[:header+1])
	_, e := io.ReadFull(stream, p[header+1:])
	return p, e
}
func (d *Device) reader(a *attachment) {
	defer d.wg.Done()
	defer d.remove(a)
	for {
		p, e := readH4(a.stream)
		if e != nil {
			return
		}
		d.mu.Lock()
		for d.current == a && len(d.rx) >= 256 {
			d.cond.Wait()
		}
		if d.current != a {
			d.mu.Unlock()
			return
		}
		d.rx = append(d.rx, p)
		d.events |= 1
		d.mu.Unlock()
		d.wake()
	}
}
func (d *Device) writer(a *attachment) {
	defer d.wg.Done()
	defer d.remove(a)
	for {
		select {
		case <-a.done:
			return
		case p := <-a.tx:
			for len(p) > 0 {
				n, e := a.stream.Write(p)
				if e != nil || n == 0 {
					return
				}
				p = p[n:]
			}
			d.mu.Lock()
			if d.current != a {
				d.mu.Unlock()
				return
			}
			d.txCount--
			ready := d.blocked && d.txCount <= 32
			if ready {
				d.blocked = false
				d.events |= 2
			}
			d.mu.Unlock()
			if ready {
				d.wake()
			}
		}
	}
}
func neg(n int32) uint64 { return uint64(int64(n)) }
func (d *Device) Call(_ context.Context, name string, m api.Memory, args []uint64) (uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch name {
	case "wasm_driver_bt_init":
		d.probed = true
		return 1, true
	case "wasm_driver_bt_status":
		v := uint32(d.id)<<16 | d.events
		d.events = 0
		return uint64(v), true
	case "wasm_driver_bt_close":
		return 0, true
	case "wasm_driver_bt_info", "wasm_driver_bt_open", "wasm_driver_bt_send", "wasm_driver_bt_rx_len", "wasm_driver_bt_recv":
	default:
		return 0, false
	}
	if len(args) == 0 || d.current == nil || args[0] != uint64(d.id) {
		if name == "wasm_driver_bt_recv" || name == "wasm_driver_bt_rx_len" {
			return 0, true
		}
		return neg(-19), true
	}
	switch name {
	case "wasm_driver_bt_info":
		return uint64(d.current.bus), true
	case "wasm_driver_bt_open":
		return 0, true
	case "wasm_driver_bt_rx_len":
		if len(d.rx) > 0 {
			return uint64(len(d.rx[0])), true
		}
		return 0, true
	}
	if len(args) < 3 || args[1] > math.MaxUint32 || args[2] > math.MaxUint32 || m == nil {
		return neg(-14), true
	}
	b, ok := m.Read(uint32(args[1]), uint32(args[2]))
	if !ok {
		return neg(-14), true
	}
	if name == "wasm_driver_bt_send" {
		if len(b) < 2 {
			return 0, true
		}
		if d.txCount >= 64 {
			d.blocked = true
			return neg(-11), true
		}
		d.current.tx <- append([]byte(nil), b...)
		d.txCount++
		return 0, true
	}
	if len(d.rx) == 0 {
		return 0, true
	}
	p := d.rx[0]
	d.rx[0] = nil
	d.rx = d.rx[1:]
	copy(b, p)
	d.cond.Signal()
	return uint64(len(p)), true
}
func (d *Device) SaveState(dst map[string]json.RawMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.probed {
		dst["bluetooth"] = json.RawMessage("null")
	} else {
		dst["bluetooth"], _ = json.Marshal(struct {
			Last uint16 `json:"lastId"`
		}{d.last})
	}
	return nil
}
func (d *Device) RestoreState(src map[string]json.RawMessage) error {
	b := src["bluetooth"]
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	var s struct {
		Last uint16 `json:"lastId"`
	}
	if e := json.Unmarshal(b, &s); e != nil {
		return e
	}
	d.mu.Lock()
	d.probed = true
	d.last = max(d.last, s.Last)
	if d.current != nil {
		d.next()
		d.rx = nil
		d.cond.Broadcast()
	}
	d.events |= 4
	d.mu.Unlock()
	d.wake()
	return nil
}
