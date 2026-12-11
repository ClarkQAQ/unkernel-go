package usb

import (
	"context"
	"encoding/binary"
	"errors"
	driver "github.com/tridentsx/go-usb"
	"io"
	"sync"
	"syscall"
	"time"
)

type DeviceInfo struct {
	Path            string
	Vendor, Product uint16
}

func List() ([]DeviceInfo, error) {
	list, e := driver.DeviceList()
	if e != nil {
		return nil, e
	}
	out := make([]DeviceInfo, 0, len(list))
	for _, d := range list {
		out = append(out, DeviceInfo{d.Path, d.Descriptor.VendorID, d.Descriptor.ProductID})
	}
	return out, nil
}

type native struct {
	h       *driver.DeviceHandle
	watch   driver.HotplugHandle
	speed   uint32
	mu      sync.Mutex
	config  byte
	claimed map[byte]bool
	alt     map[byte]byte
}

func Open(vid, pid uint16) (Backend, error) {
	h, e := driver.OpenDevice(vid, pid)
	if e != nil {
		return nil, e
	}
	return newNative(h), nil
}
func OpenPath(path string) (Backend, error) {
	devices, e := driver.DeviceList()
	if e != nil {
		return nil, e
	}
	for _, d := range devices {
		if d.Path == path {
			h, e := d.Open()
			if e != nil {
				return nil, e
			}
			return newNative(h), nil
		}
	}
	return nil, driver.ErrDeviceNotFound
}
func newNative(h *driver.DeviceHandle) *native {
	s, e := h.GetSpeed()
	speed := uint32(2)
	if e == nil {
		switch s {
		case driver.SpeedLow:
			speed = 1
		case driver.SpeedHigh:
			speed = 3
		case driver.SpeedSuper, driver.SpeedSuperPlus:
			speed = 5
		}
	}
	return &native{h: h, speed: speed, claimed: make(map[byte]bool), alt: make(map[byte]byte)}
}
func (n *native) Speed() uint32 { return n.speed }
func (n *native) Close() error {
	if n.watch != nil {
		_ = n.watch.Deregister()
	}
	return n.h.Close()
}
func (n *native) watchDisconnect(left func()) {
	d := n.h.Device()
	if d == nil || d.Path == "" {
		return
	}
	n.watch, _ = driver.RegisterHotplugCallback(d.Descriptor.VendorID, d.Descriptor.ProductID, func(event driver.HotplugEvent, dev *driver.Device) {
		if event == driver.HotplugEventLeft && dev != nil && d.Path == dev.Path {
			left()
		}
	})
}
func (n *native) Reset(ctx context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.config == 0 {
		return nil
	}
	if e := n.h.ResetDevice(); e != nil {
		return usbError(e)
	}
	n.config = 0
	clear(n.claimed)
	clear(n.alt)
	return nil
}
func usbError(e error) error {
	if e == nil {
		return nil
	}
	switch {
	case errors.Is(e, driver.ErrNoDevice), errors.Is(e, driver.ErrDeviceNotFound), errors.Is(e, syscall.ENODEV):
		return disconnected
	case errors.Is(e, driver.ErrPipe), errors.Is(e, syscall.EPIPE):
		return StatusError(-32)
	case errors.Is(e, driver.ErrOverflow):
		return StatusError(-75)
	case errors.Is(e, driver.ErrNotSupported):
		return StatusError(-95)
	case errors.Is(e, driver.ErrTimeout), errors.Is(e, context.DeadlineExceeded):
		return StatusError(-110)
	case errors.Is(e, driver.ErrInvalidParameter):
		return invalid
	case errors.Is(e, context.Canceled):
		return StatusError(-104)
	default:
		return protocol
	}
}
func (n *native) configure(v byte) error {
	if n.config == v {
		return nil
	}
	for iface := range n.claimed {
		if e := n.h.ReleaseInterface(iface); e != nil {
			return e
		}
		delete(n.claimed, iface)
	}
	if v == 0 {
		n.config = 0
		clear(n.alt)
		return nil
	}
	current, e := n.h.GetConfiguration()
	if e != nil || current != int(v) {
		if e = n.h.SetConfiguration(int(v)); e != nil {
			return e
		}
	}
	desc := n.h.Descriptor()
	found := false
	for i := 0; i < int(desc.NumConfigurations); i++ {
		raw, e := n.h.RawConfigDescriptor(uint8(i))
		if e != nil {
			return e
		}
		if len(raw) < 9 || raw[5] != v {
			continue
		}
		found = true
		for len(raw) >= 2 {
			l := int(raw[0])
			if l < 2 || l > len(raw) {
				return invalid
			}
			if raw[1] == 4 && l >= 9 && raw[3] == 0 {
				iface := raw[2]
				if e = n.h.ClaimInterface(iface); e == nil {
					n.claimed[iface] = true
				}
			}
			raw = raw[l:]
		}
		break
	}
	if !found {
		return invalid
	}
	n.config = v
	clear(n.alt)
	return nil
}
func (n *native) control(t *Transfer) (int, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	a := t.Setup
	v := binary.LittleEndian.Uint16(a[2:])
	idx := binary.LittleEndian.Uint16(a[4:])
	buf := t.Data
	if q := int(binary.LittleEndian.Uint16(a[6:])); q < len(buf) {
		buf = buf[:q]
	}
	switch [2]byte{a[0], a[1]} {
	case [2]byte{0, 5}, [2]byte{0, 0x30}, [2]byte{0, 0x31}:
		return len(buf), nil
	case [2]byte{0, 9}:
		return 0, n.configure(byte(v))
	case [2]byte{0x80, 8}:
		return copy(buf, []byte{n.config}), nil
	case [2]byte{0x81, 10}:
		return copy(buf, []byte{n.alt[byte(idx)]}), nil
	case [2]byte{1, 11}:
		e := n.h.SetInterfaceAltSetting(byte(idx), byte(v))
		if e == nil {
			n.alt[byte(idx)] = byte(v)
		}
		return 0, e
	case [2]byte{2, 1}:
		if v == 0 {
			return 0, n.h.ClearHalt(byte(idx))
		}
	case [2]byte{0x80, 6}:
		if v>>8 == 2 {
			raw, e := n.h.RawConfigDescriptor(byte(v))
			if e != nil {
				return 0, e
			}
			return copy(buf, raw), nil
		}
		if len(buf) == 0 {
			return 0, nil
		}
		return n.h.RawDescriptor(byte(v>>8), byte(v), idx, buf)
	}
	return n.h.ControlTransfer(a[0], a[1], v, idx, buf, 5*time.Second)
}

type pending interface {
	Submit() error
	Wait() error
	Cancel() error
}

func wait(ctx context.Context, t pending) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if e := t.Submit(); e != nil {
		return e
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { t.Cancel(); close(done) })
	e := t.Wait()
	if !stop() {
		<-done
	}
	return e
}
func (n *native) stream(ctx context.Context, t *Transfer) (int, error) {
	if len(t.Data) == 0 && t.Type == 2 {
		return n.h.BulkTransferWithOptions(t.Endpoint, nil, time.Second, true)
	}
	var x *driver.AsyncTransfer
	var e error
	if t.Type == 2 {
		x, e = n.h.NewBulkTransfer(t.Endpoint, len(t.Data))
	} else {
		x, e = n.h.NewInterruptTransfer(t.Endpoint, len(t.Data))
	}
	if e != nil {
		return 0, e
	}
	if !t.in() {
		if e = x.Fill(t.Data); e != nil {
			return 0, e
		}
	}
	if e = wait(ctx, x); e != nil {
		return 0, e
	}
	k := min(len(t.Data), max(0, x.ActualLength()))
	if t.in() {
		k = copy(t.Data[:k], x.Buffer())
	} else if t.Type == 2 && t.Flags&1 != 0 && t.MaxPacket != 0 && k > 0 && k%int(t.MaxPacket) == 0 {
		_, e = n.h.BulkTransferWithOptions(t.Endpoint, nil, time.Second, true)
	}
	return k, e
}
func (n *native) iso(ctx context.Context, t *Transfer) (int, error) {
	actual := 0
	for i := 0; i < len(t.Packets); {
		size := t.Packets[i].Length
		if size == 0 {
			i++
			continue
		}
		end := i + 1
		for end < len(t.Packets) && t.Packets[end].Length == size {
			end++
		}
		x, e := n.h.NewIsochronousTransfer(t.Endpoint, end-i, size)
		if e != nil {
			return actual, e
		}
		if !t.in() {
			b := x.Buffer()
			for j, p := range t.Packets[i:end] {
				copy(b[j*size:], t.Data[p.Offset:p.Offset+size])
			}
		}
		e = wait(ctx, x)
		packets := x.Packets()
		b := x.Buffer()
		for j := i; j < end; j++ {
			p := &t.Packets[j]
			k := j - i
			if e != nil || k >= len(packets) {
				p.Status = int32(protocol)
				continue
			}
			p.Actual = min(size, int(packets[k].ActualLength))
			if packets[k].Status != 0 {
				p.Status = int32(protocol)
			}
			if t.in() && k*size+p.Actual <= len(b) {
				copy(t.Data[p.Offset:p.Offset+p.Actual], b[k*size:k*size+p.Actual])
			}
			actual += p.Actual
		}
		if closer, ok := any(x).(io.Closer); ok {
			closer.Close()
		}
		if e != nil {
			return actual, e
		}
		i = end
	}
	return actual, nil
}
func (n *native) Transfer(ctx context.Context, t *Transfer) (int, error) {
	var k int
	var e error
	switch t.Type {
	case 0:
		k, e = n.control(t)
	case 1:
		k, e = n.iso(ctx, t)
	case 2, 3:
		k, e = n.stream(ctx, t)
	default:
		return 0, invalid
	}
	if e != nil {
		var se StatusError
		if errors.As(e, &se) {
			return k, e
		}
		e = usbError(e)
	}
	return k, e
}
