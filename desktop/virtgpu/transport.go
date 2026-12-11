// SPDX-License-Identifier: MIT
// Adapted from pithings/unkernel, Copyright (C) 2026 Pooya Parsa.
// Package virtgpu provides a split-ring virtio GPU with one 2D KMS scanout.
package virtgpu

import (
	"context"
	"encoding/binary"
	"image"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/tetratelabs/wazero/api"
	"unkernel/desktop/display"
)

var le = binary.LittleEndian
var queueSizes = [2]uint32{256, 16}

const features = 1<<32 | 2

type queue struct {
	Num   uint32 `json:"num"`
	Desc  uint32 `json:"desc"`
	Avail uint32 `json:"avail"`
	Used  uint32 `json:"used"`
	Last  uint16 `json:"lastAvail"`
}
type Device struct {
	renderer            Renderer
	contexts            map[uint32]bool
	mu                  sync.Mutex
	display             *display.Device
	size                display.Size
	told                bool
	probed              bool
	irq                 func(uint32)
	queues              [2]*queue
	status, events, isr uint32
	accepted            uint64
	resources           map[uint32]*resource
	scan                *resource
	crop                image.Rectangle
}

func New(d *display.Device) *Device {
	if d == nil {
		d = display.New(display.Size{})
	}
	v := &Device{display: d, resources: make(map[uint32]*resource), contexts: make(map[uint32]bool)}
	v.mu.Lock()
	v.size = fitSize(d.BindScanout(v.frame, v.resize))
	v.mu.Unlock()
	return v
}
func (v *Device) SetIRQ(f func(uint32)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.irq = f
	if v.isr != 0 && f != nil {
		f(10)
	}
}
func (v *Device) reset() {
	v.resetRenderer()
	v.accepted, v.status, v.isr, v.events = 0, 0, 0, 0
	v.queues = [2]*queue{}
	clear(v.resources)
	v.scan = nil
	v.told = false
}
func (v *Device) Close() error {
	v.display.BindScanout(nil, nil)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.reset()
	v.irq = nil
	return nil
}
func (v *Device) raise(flags uint32) {
	v.isr |= flags
	if v.irq != nil {
		v.irq(10)
	}
}
func (v *Device) resize(s display.Size) {
	v.mu.Lock()
	defer v.mu.Unlock()
	s = fitSize(s)
	if s == v.size {
		return
	}
	v.size = s
	if v.told && v.status&4 != 0 {
		v.events |= 1
		v.raise(2)
	}
}

func memory(m api.Memory, at, n uint64) ([]byte, bool) {
	if at > math.MaxUint32 || n > math.MaxUint32 {
		return nil, false
	}
	return m.Read(uint32(at), uint32(n))
}
func newQueue(m api.Memory, i, n, desc, avail, used uint64) (*queue, bool) {
	if i >= 2 || n == 0 || n > uint64(queueSizes[i]) || n&(n-1) != 0 || (desc&15|avail&1|used&3) != 0 {
		return nil, false
	}
	for _, b := range [][2]uint64{{desc, 16 * n}, {avail, 6 + 2*n}, {used, 6 + 8*n}} {
		if _, ok := memory(m, b[0], b[1]); !ok {
			return nil, false
		}
	}
	return &queue{Num: uint32(n), Desc: uint32(desc), Avail: uint32(avail), Used: uint32(used)}, true
}

func (v *Device) Call(_ context.Context, name string, m api.Memory, a []uint64) (uint64, bool) {
	if !strings.HasPrefix(name, "wasm_driver_virtio_") {
		return 0, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if name == "wasm_driver_virtio_init" {
		v.probed = true
		if a[0] == 0 {
			return 16, true
		}
		return 0, true
	}
	if a[0] != 0 {
		switch name {
		case "wasm_driver_virtio_set_features":
			return uint64(math.MaxUint32 - 18), true
		case "wasm_driver_virtio_queue_set":
			return uint64(math.MaxUint32 - 1), true
		}
		return 0, true
	}
	switch name {
	case "wasm_driver_virtio_features":
		return v.offered(), true
	case "wasm_driver_virtio_set_features":
		if a[1]&^v.offered() != 0 {
			return math.MaxUint32 - 21, true
		}
		v.accepted = a[1]
	case "wasm_driver_virtio_config":
		buf, ok := memory(m, a[2], a[3])
		if !ok {
			break
		}
		if a[4] != 0 {
			if a[1] == 4 && len(buf) >= 4 {
				v.events &^= le.Uint32(buf)
			}
			break
		}
		var cfg [16]byte
		le.PutUint32(cfg[:], v.events)
		le.PutUint32(cfg[8:], 1)
		if v.renderer != nil {
			le.PutUint32(cfg[12:], 2)
		}
		clear(buf)
		if a[1] < 16 {
			copy(buf, cfg[a[1]:])
		}
	case "wasm_driver_virtio_status":
		v.status = uint32(a[1]) & 255
		if v.status == 0 {
			v.reset()
		}
	case "wasm_driver_virtio_queue_max":
		if a[1] < 2 {
			return uint64(queueSizes[a[1]]), true
		}
	case "wasm_driver_virtio_queue_set":
		i := a[1]
		if i >= 2 {
			return math.MaxUint32 - 1, true
		}
		if a[2] == 0 {
			v.queues[i] = nil
			break
		}
		q, ok := newQueue(m, i, a[2], a[3], a[4], a[5])
		if !ok {
			return math.MaxUint32 - 21, true
		}
		v.queues[i] = q
	case "wasm_driver_virtio_notify":
		if i := a[1]; i < 2 && v.queues[i] != nil {
			if !v.drain(m, v.queues[i], i == 1) {
				v.status |= 64
				v.queues = [2]*queue{}
			}
		}
	case "wasm_driver_virtio_interrupt":
		x := v.isr
		v.isr = 0
		return uint64(x), true
	default:
		return 0, false
	}
	return 0, true
}

func (v *Device) drain(m api.Memory, q *queue, cursor bool) bool {
	desc, ok := m.Read(q.Desc, q.Num*16)
	if !ok {
		return false
	}
	avail, ok := m.Read(q.Avail, 6+q.Num*2)
	if !ok {
		return false
	}
	used, ok := m.Read(q.Used, 6+q.Num*8)
	if !ok {
		return false
	}
	// Linux publishes the available index after the descriptors. Each ring starts
	// with two aligned little-endian uint16 fields (flags and index).
	ringWord := func(addr uint32) func() uint16 {
		buf, _ := m.Read(addr&^3, 4)
		p := (*uint32)(unsafe.Pointer(&buf[0]))
		shift := (addr & 2) * 8
		return func() uint16 { return uint16(atomic.LoadUint32(p) >> shift) }
	}
	availFlags, availIndex := ringWord(q.Avail), ringWord(q.Avail+2)
	us := (*uint32)(unsafe.Pointer(&used[0]))
	for {
		pending := availIndex() - q.Last
		if pending == 0 {
			return true
		}
		if uint32(pending) > q.Num {
			return false
		}
		head := le.Uint16(avail[4+2*(uint32(q.Last)%q.Num):])
		q.Last++
		var req []byte
		var writable [][]byte
		var index = uint32(head)
		for count := uint32(0); ; count++ {
			if count >= q.Num || index >= q.Num {
				return false
			}
			d := desc[index*16:]
			b, ok := memory(m, le.Uint64(d), uint64(le.Uint32(d[8:])))
			if !ok {
				return false
			}
			flags := le.Uint16(d[12:])
			if flags&4 != 0 {
				return false
			}
			if flags&2 != 0 {
				writable = append(writable, b)
			} else {
				if len(writable) != 0 {
					return false
				}
				if !cursor {
					if count == 0 {
						req = b
					} else if count == 1 {
						tmp := make([]byte, 0, len(req)+len(b))
						tmp = append(tmp, req...)
						req = append(tmp, b...)
					} else {
						req = append(req, b...)
					}
				}
			}
			if flags&1 == 0 {
				break
			}
			index = uint32(le.Uint16(d[14:]))
		}
		var n int
		if !cursor {
			rsp := v.command(m, req)
			if len(req) >= 24 && req[4]&1 != 0 {
				rsp[4] = req[4] & 3
				copy(rsp[8:21], req[8:21])
			}
			for _, b := range writable {
				n += copy(b, rsp[n:])
				if n == len(rsp) {
					break
				}
			}
		}
		old := atomic.LoadUint32(us)
		pos := 4 + 8*(uint32(uint16(old>>16))%q.Num)
		le.PutUint32(used[pos:], uint32(head))
		le.PutUint32(used[pos+4:], uint32(n))
		atomic.StoreUint32(us, (old&65535)|uint32(uint16(old>>16)+1)<<16)
		if availFlags()&1 == 0 {
			v.raise(1)
		}
	}
}
