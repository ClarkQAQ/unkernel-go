// Package display exposes the guest framebuffer and Linux evdev input.
package display

import (
	"context"
	"encoding/binary"
	"errors"
	"image"
	"sync"

	"github.com/tetratelabs/wazero/api"
)

type Size struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}
type Mode struct {
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Stride int    `json:"stride"`
	Format uint32 `json:"format"`
}
type State struct {
	Addr    uint32 `json:"addr"`
	Mode    *Mode  `json:"mode"`
	Offered Size   `json:"offered"`
}
type Event struct {
	Device, Type, Code uint16
	Value              int32
}
type InputState struct {
	Mask          uint32   `json:"mask"`
	Keys          []uint16 `json:"keys"`
	Buttons       []uint16 `json:"buttons"`
	TabletButtons []uint16 `json:"tabletButtons"`
	Queue         []int32  `json:"queue"`
}
type Device struct {
	mu       sync.Mutex
	state    State
	mem      api.Memory
	queue    []Event
	mask     uint32
	held     [3]map[uint16]bool
	raise    func(uint32)
	scanout  func(*image.NRGBA) *image.NRGBA
	onResize func(Size)
}

func New(size Size) *Device {
	if size.Width <= 0 {
		size.Width = 640
	}
	if size.Height <= 0 {
		size.Height = 480
	}
	d := &Device{state: State{Offered: size}}
	for i := range d.held {
		d.held[i] = map[uint16]bool{}
	}
	return d
}
func (d *Device) BindMemory(m api.Memory) { d.mu.Lock(); d.mem = m; d.mu.Unlock() }
func (d *Device) SetIRQ(fn func(uint32))  { d.mu.Lock(); d.raise = fn; d.mu.Unlock() }

// BindScanout installs a KMS scanout and returns the current preferred mode.
func (d *Device) BindScanout(frame func(*image.NRGBA) *image.NRGBA, resized func(Size)) Size {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.scanout, d.onResize = frame, resized
	return d.state.Offered
}
func (d *Device) SetSize(s Size) {
	if s.Width <= 0 || s.Height <= 0 {
		return
	}
	d.mu.Lock()
	changed := d.state.Offered != s
	d.state.Offered = s
	notify := d.onResize
	d.mu.Unlock()
	if changed && notify != nil {
		notify(s)
	}
}
func (d *Device) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mem = nil
	d.scanout, d.onResize = nil, nil
	d.state.Mode = nil
	d.queue = nil
	return nil
}
func (d *Device) enqueue(e Event) {
	d.queue = append(d.queue, e)
	if e.Type == 1 {
		if e.Value == 0 {
			delete(d.held[e.Device], e.Code)
		} else {
			d.held[e.Device][e.Code] = true
		}
	}
}
func (d *Device) Input(events ...Event) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	accepted := false
	for _, e := range events {
		if e.Device > 2 || d.mask&(1<<e.Device) == 0 {
			continue
		}
		d.enqueue(e)
		accepted = true
	}
	if accepted && d.raise != nil {
		d.raise(5)
	}
	return accepted
}
func (d *Device) Call(_ context.Context, name string, m api.Memory, a []uint64) (uint64, bool) {
	switch name {
	case "wasm_driver_fb_init", "wasm_driver_input_init":
		return 0, true
	case "wasm_driver_fb_mode", "wasm_driver_fb_attach", "wasm_driver_input_read", "wasm_driver_input_state":
	default:
		return 0, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch name {
	case "wasm_driver_fb_mode":
		s := d.state.Offered
		return uint64(min(s.Width, 65535))<<16 | uint64(min(s.Height, 65535)), true
	case "wasm_driver_fb_attach":
		d.state.Mode = nil
		d.state.Addr = 0
		if a[0] != 0 && a[0] <= 0xffffffff && a[1] <= 4096 && a[2] <= 4096 && a[3] <= 0xffffffff && a[3] >= 4*a[1] && (a[4] == 0x34325258 || a[4] == 0x34325241) && a[0]+a[3]*a[2] <= uint64(m.Size()) {
			d.state.Addr = uint32(a[0])
			d.state.Mode = &Mode{int(a[1]), int(a[2]), int(a[3]), uint32(a[4])}
		}
	case "wasm_driver_input_state":
		mask := uint32(a[0])
		for device, keys := range d.held {
			if d.mask&^mask&(1<<device) == 0 {
				continue
			}
			for code := range keys {
				d.enqueue(Event{uint16(device), 1, code, 0})
			}
			d.enqueue(Event{Device: uint16(device)})
		}
		d.mask = mask
		if len(d.queue) > 0 && d.raise != nil {
			d.raise(5)
		}
	case "wasm_driver_input_read":
		n := min(uint64(len(d.queue)), a[1])
		if a[0] > 0xffffffff {
			return 0, true
		}
		buf, ok := m.Read(uint32(a[0]), uint32(12*n))
		if !ok {
			return 0, true
		}
		for _, e := range d.queue[:n] {
			le := binary.LittleEndian
			le.PutUint16(buf, e.Device)
			le.PutUint16(buf[2:], e.Type)
			le.PutUint16(buf[4:], e.Code)
			le.PutUint16(buf[6:], 0)
			le.PutUint32(buf[8:], uint32(e.Value))
			buf = buf[12:]
		}
		d.queue = d.queue[n:]
		return n, true
	}
	return 0, true
}

// Frame copies the active KMS scanout or guest framebuffer into reusable storage.
func (d *Device) Frame(reuse *image.NRGBA) *image.NRGBA {
	d.mu.Lock()
	scanout := d.scanout
	d.mu.Unlock()
	if scanout != nil {
		if img := scanout(reuse); img != nil {
			return img
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	m := d.state.Mode
	if m == nil || d.mem == nil {
		return nil
	}
	rect := image.Rect(0, 0, m.Width, m.Height)
	src, ok := d.mem.Read(d.state.Addr, uint32(m.Height*m.Stride))
	if !ok {
		return nil
	}
	if reuse == nil || reuse.Bounds() != rect {
		reuse = image.NewNRGBA(rect)
	}
	for y := range m.Height {
		b := src[y*m.Stride:]
		dst := reuse.Pix[y*reuse.Stride:]
		for x := range m.Width {
			i := 4 * x
			alpha := uint8(255)
			if m.Format == 0x34325241 {
				alpha = b[i+3]
			}
			dst[i], dst[i+1], dst[i+2], dst[i+3] = b[i+2], b[i+1], b[i], alpha
		}
	}
	return reuse
}
func (d *Device) Snapshot() (State, InputState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := InputState{Mask: d.mask}
	lists := [3]*[]uint16{&s.Keys, &s.Buttons, &s.TabletButtons}
	for i, keys := range d.held {
		for code := range keys {
			*lists[i] = append(*lists[i], code)
		}
	}
	for _, e := range d.queue {
		s.Queue = append(s.Queue, int32(e.Device), int32(e.Type), int32(e.Code), e.Value)
	}
	return d.state, s
}
func (d *Device) Restore(s State, i InputState, memSize uint64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if m := s.Mode; m != nil && (m.Width <= 0 || m.Height <= 0 || m.Width > 4096 || m.Height > 4096 || m.Stride < 4*m.Width || uint64(m.Stride) > memSize/uint64(m.Height) || uint64(s.Addr)+uint64(m.Stride)*uint64(m.Height) > memSize) {
		return errors.New("invalid framebuffer snapshot")
	}
	if len(i.Queue)%4 != 0 {
		return errors.New("invalid evdev snapshot")
	}
	d.mask = i.Mask
	d.state = s
	for device, keys := range [][]uint16{i.Keys, i.Buttons, i.TabletButtons} {
		for _, k := range keys {
			d.held[device][k] = true
		}
	}
	for len(i.Queue) != 0 {
		q := i.Queue
		if q[0] < 0 || q[0] > 2 {
			return errors.New("invalid evdev device")
		}
		d.queue = append(d.queue, Event{uint16(q[0]), uint16(q[1]), uint16(q[2]), q[3]})
		i.Queue = q[4:]
	}
	return nil
}
