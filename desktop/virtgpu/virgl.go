package virtgpu

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"sort"

	"github.com/tetratelabs/wazero/api"
)

// Renderer accepts the upstream virgl control ABI. desktop/virgl supplies the native backend.
type Renderer interface {
	Capset(context.Context, uint32) ([]byte, uint32, error)
	Command(context.Context, []byte, []byte) (uint32, error)
	Format(context.Context, uint32) (uint32, error)
	Read(context.Context, uint32, uint32, uint32, uint32, uint32, []byte) error
}

func (v *Device) SetRenderer(r Renderer) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.probed {
		return errors.New("GPU already probed")
	}
	v.renderer = r
	return nil
}
func (v *Device) offered() uint64 {
	if v.renderer != nil {
		return features | 1
	}
	return features
}
func (v *Device) renderCommand(b, data []byte) uint32 {
	code, e := v.renderer.Command(context.Background(), b, data)
	if e != nil {
		slog.Debug("virtio-gpu renderer error", "opcode", le.Uint32(b), "error", e)
		return 0x1200
	}
	if code == 0 {
		return okNoData
	}
	return code
}
func control(cmd, ctx uint32, body int) []byte {
	b := make([]byte, 24+body)
	le.PutUint32(b, cmd)
	le.PutUint32(b[16:], ctx)
	return b
}

func (v *Device) command3d(m api.Memory, cmd []byte) []byte {
	b := cmd[24:]
	op := le.Uint32(cmd)
	ctx := le.Uint32(cmd[16:])
	if op >= 0x202 && ctx != 0 {
		if _, ok := v.contexts[ctx]; !ok {
			if code := v.renderCommand(control(0x200, ctx, 72), nil); code != okNoData {
				return response(code, 0)
			}
			v.contexts[ctx] = false
		}
	}
	var result uint32
	switch op {
	case 0x108, 0x109:
		if len(b) < 4 {
			break
		}
		index := le.Uint32(b)
		if op == 0x108 {
			if index > 1 {
				break
			}
			out := response(0x1102, 16)
			le.PutUint32(out[24:], index+1)
			le.PutUint32(out[28:], index+1)
			size := uint32(308)
			if index == 1 {
				size = 1408
			}
			le.PutUint32(out[32:], size)
			return out
		}
		if len(b) < 8 {
			break
		}
		data, ver, e := v.renderer.Capset(context.Background(), index)
		if e != nil || le.Uint32(b[4:]) > ver {
			break
		}
		out := response(0x1103, len(data))
		copy(out[24:], data)
		return out
	case 0x200, 0x201, 0x207:
		result = v.renderCommand(cmd, nil)
		if result == okNoData {
			switch op {
			case 0x200:
				v.contexts[ctx] = false
			case 0x201:
				delete(v.contexts, ctx)
			case 0x207:
				v.contexts[ctx] = true
			}
		}
		return response(result, 0)
	case 0x202, 0x203:
		if len(b) < 4 {
			break
		}
		if r := v.resources[le.Uint32(b)]; r != nil && !r.native {
			return response(okNoData, 0)
		}
		return response(v.renderCommand(cmd, nil), 0)
	case 0x204:
		if len(b) < 44 {
			break
		}
		id := le.Uint32(b)
		if id == 0 || v.resources[id] != nil {
			return response(invalidResource, 0)
		}
		result = v.renderCommand(cmd, nil)
		if result == okNoData {
			format := le.Uint32(b[8:])
			v.resources[id] = &resource{id: id, native: true, target: le.Uint32(b[4:]), format: format, width: int(le.Uint32(b[16:])), height: int(le.Uint32(b[20:])), channels: channels[format]}
		}
		return response(result, 0)
	case 0x205, 0x206:
		if len(b) < 48 {
			break
		}
		r := v.resources[le.Uint32(b[32:])]
		if r == nil || !r.native {
			return response(invalidResource, 0)
		}
		return response(v.transfer3d(m, r, cmd, op == 0x205), 0)
	}
	return response(invalidParameter, 0)
}
func (v *Device) transfer3d(m api.Memory, r *resource, cmd []byte, upload bool) uint32 {
	b := cmd[24:]
	row := uint64(le.Uint32(b[12:]))
	rows, layers := uint64(1), uint64(1)
	offset := le.Uint64(b[24:])
	stride, layer := uint64(le.Uint32(b[40:])), uint64(le.Uint32(b[44:]))
	if r.target != 0 {
		layout, e := v.renderer.Format(context.Background(), r.format)
		bw, bh, bs := uint64(layout&255), uint64(layout>>8&255), uint64(layout>>16)
		if e != nil || bw == 0 || bh == 0 || bs == 0 {
			return invalidParameter
		}
		rows = (max(1, uint64(le.Uint32(b[16:]))) + bh - 1) / bh
		layers = max(1, uint64(le.Uint32(b[20:])))
		row = (max(1, row) + bw - 1) / bw * bs
		level := le.Uint32(b[36:])
		if stride == 0 {
			stride = (max(1, uint64(r.width)>>level) + bw - 1) / bw * bs
		}
		if layer == 0 {
			layer = (max(1, uint64(r.height)>>level) + bh - 1) / bh * stride
		}
	}
	pages, _ := m.Grow(0)
	maxSize := uint64(pages) * 65536
	if row == 0 || row > maxSize/rows/layers || row*rows*layers > math.MaxUint32 {
		return invalidParameter
	}
	size := row * rows * layers
	data := make([]byte, int(size))
	copyRows := func(writeGuest bool) bool {
		var pos uint64
		for z := range layers {
			if z > 0 && layer > (math.MaxUint64-offset)/z {
				return false
			}
			base := offset + z*layer
			for y := range rows {
				if y > 0 && stride > (math.MaxUint64-base)/y {
					return false
				}
				if !r.copyBacking(m, base+y*stride, data[pos:pos+row], writeGuest) {
					return false
				}
				pos += row
			}
		}
		return true
	}
	if upload && !copyRows(false) {
		return invalidParameter
	}
	buf := bytes.Clone(cmd)
	le.PutUint64(buf[48:], 0)
	s, l := uint32(0), uint32(0)
	if r.target != 0 {
		s, l = uint32(row), uint32(row*rows)
	}
	le.PutUint32(buf[64:], s)
	le.PutUint32(buf[68:], l)
	code := v.renderCommand(buf, data)
	if code == okNoData && !upload && !copyRows(true) {
		return invalidParameter
	}
	return code
}
func (r *resource) copyBacking(m api.Memory, offset uint64, data []byte, write bool) bool {
	i := sort.Search(len(r.backing), func(i int) bool { b := r.backing[i]; return b.start+uint64(b.length) > offset })
	for _, b := range r.backing[i:] {
		skip := offset - b.start
		n := min(uint64(len(data)), uint64(b.length)-skip)
		p, ok := memory(m, uint64(b.addr)+skip, n)
		if !ok {
			return false
		}
		if write {
			copy(p, data[:n])
		} else {
			copy(data[:n], p)
		}
		offset += n
		data = data[n:]
		if len(data) == 0 {
			return true
		}
	}
	return len(data) == 0
}
func (v *Device) resetRenderer() {
	if v.renderer == nil {
		return
	}
	for id, r := range v.resources {
		if r.native {
			cmd := control(0x102, 0, 8)
			le.PutUint32(cmd[24:], id)
			v.renderCommand(cmd, nil)
		}
	}
	for ctx := range v.contexts {
		v.renderCommand(control(0x201, ctx, 0), nil)
	}
	clear(v.contexts)
}
