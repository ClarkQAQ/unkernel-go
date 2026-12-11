// SPDX-License-Identifier: MIT
// Adapted from pithings/unkernel, Copyright (C) 2026 Pooya Parsa.
package virtgpu

import (
	"context"
	"image"
	"math"
	"sort"

	"github.com/tetratelabs/wazero/api"
	"unkernel/desktop/display"
)

const (
	okNoData         = 0x1100
	invalidScanout   = 0x1202
	invalidResource  = 0x1203
	invalidParameter = 0x1205
)

type extent struct {
	addr, length uint32
	start        uint64
}
type resource struct {
	native             bool
	id, format, target uint32
	width, height      int
	channels           [3]byte
	backing            []extent
	pixels             *image.NRGBA
}

var channels = map[uint32][3]byte{
	1: {2, 1, 0}, 2: {2, 1, 0}, 3: {1, 2, 3}, 4: {1, 2, 3}, 67: {0, 1, 2}, 68: {3, 2, 1}, 121: {3, 2, 1}, 134: {0, 1, 2},
}

func response(code uint32, body int) []byte {
	b := make([]byte, 24+body)
	le.PutUint32(b, code)
	return b
}
func bounds(b []byte) image.Rectangle {
	x, y := int(le.Uint32(b)), int(le.Uint32(b[4:]))
	return image.Rect(x, y, x+int(le.Uint32(b[8:])), y+int(le.Uint32(b[12:])))
}
func fits(rect image.Rectangle, r *resource) bool {
	return rect.Min.X >= 0 && rect.Min.Y >= 0 && rect.Max.X <= r.width && rect.Max.Y <= r.height
}
func (v *Device) command(m api.Memory, b []byte) []byte {
	if len(b) < 24 {
		return response(invalidParameter, 0)
	}
	full := b
	cmd := le.Uint32(b)
	if v.renderer != nil && (cmd == 0x108 || cmd == 0x109 || cmd >= 0x200 && cmd <= 0x207) {
		return v.command3d(m, b)
	}
	b = b[24:]
	switch cmd {
	case 0x100: // GET_DISPLAY_INFO
		v.told = true
		r := response(0x1101, 16*24)
		le.PutUint32(r[32:], uint32(v.size.Width))
		le.PutUint32(r[36:], uint32(v.size.Height))
		le.PutUint32(r[40:], 1)
		return r
	case 0x10a: // GET_EDID
		if len(b) < 8 {
			break
		}
		if le.Uint32(b) != 0 {
			return response(invalidScanout, 0)
		}
		r := response(0x1104, 8+1024)
		le.PutUint32(r[24:], 128)
		copy(r[32:], edid(v.size))
		return r
	case 0x108:
		return response(invalidParameter, 0)
	case 0x101: // RESOURCE_CREATE_2D
		if len(b) < 16 {
			break
		}
		id := le.Uint32(b)
		if id == 0 || v.resources[id] != nil {
			return response(invalidResource, 0)
		}
		rgb, ok := channels[le.Uint32(b[4:])]
		w, h := le.Uint32(b[8:]), le.Uint32(b[12:])
		if !ok || w == 0 || h == 0 || w > 16384 || h > 16384 {
			break
		}
		v.resources[id] = &resource{width: int(w), height: int(h), channels: rgb}
		return response(okNoData, 0)
	case 0x102, 0x107: // RESOURCE_UNREF and RESOURCE_DETACH_BACKING
		if len(b) < 8 {
			break
		}
		id := le.Uint32(b)
		r := v.resources[id]
		if r == nil {
			return response(invalidResource, 0)
		}
		if cmd == 0x102 {
			if r.native {
				if code := v.renderCommand(full, nil); code != okNoData {
					return response(code, 0)
				}
			}
			delete(v.resources, id)
			if v.scan == r {
				v.scan = nil
			}
		} else {
			r.backing = nil
		}
		return response(okNoData, 0)
	case 0x106: // RESOURCE_ATTACH_BACKING
		if len(b) < 8 {
			break
		}
		r := v.resources[le.Uint32(b)]
		if r == nil {
			return response(invalidResource, 0)
		}
		n := int(le.Uint32(b[4:]))
		if n > (len(b)-8)/16 {
			break
		}
		pages := make([]extent, n)
		var off uint64
		for i := range pages {
			entry := b[8+16*i:]
			p, l := le.Uint64(entry), le.Uint32(entry[8:])
			if _, ok := memory(m, p, uint64(l)); !ok {
				return response(invalidParameter, 0)
			}
			pages[i] = extent{uint32(p), l, off}
			off += uint64(l)
		}
		r.backing = pages
		return response(okNoData, 0)
	case 0x103: // SET_SCANOUT
		if len(b) < 24 {
			break
		}
		if le.Uint32(b[16:]) != 0 {
			return response(invalidScanout, 0)
		}
		id, rect := le.Uint32(b[20:]), bounds(b)
		if id == 0 || rect.Empty() {
			v.scan = nil
			return response(okNoData, 0)
		}
		r := v.resources[id]
		if r == nil {
			return response(invalidResource, 0)
		}
		if !fits(rect, r) {
			break
		}
		if r.native {
			if _, ok := channels[r.format]; !ok || r.target == 0 {
				return response(invalidParameter, 0)
			}
			v.scan, v.crop = r, rect
			return response(okNoData, 0)
		}
		if r.pixels == nil {
			if m.Size() != 0 && uint64(r.width)*uint64(r.height)*4 > uint64(m.Size()) {
				return response(0x1201, 0)
			}
			r.pixels = image.NewNRGBA(image.Rect(0, 0, r.width, r.height))
			r.transfer(m, r.pixels.Bounds(), 0)
		}
		v.scan, v.crop = r, rect
		return response(okNoData, 0)
	case 0x104, 0x105: // RESOURCE_FLUSH and TRANSFER_TO_HOST_2D
		offset := 16
		if cmd == 0x105 {
			offset = 24
		}
		if len(b) < offset+8 {
			break
		}
		r := v.resources[le.Uint32(b[offset:])]
		if r == nil {
			return response(invalidResource, 0)
		}
		rect := bounds(b)
		if !fits(rect, r) {
			break
		}
		if cmd == 0x105 && r.native {
			return response(invalidResource, 0)
		}
		if cmd == 0x105 && r.pixels != nil {
			r.transfer(m, rect, le.Uint64(b[16:]))
		}
		return response(okNoData, 0)
	default:
		return response(0x1200, 0)
	}
	return response(invalidParameter, 0)
}
func (r *resource) transfer(m api.Memory, rect image.Rectangle, off uint64) {
	if rect.Empty() {
		return
	}
	stride := uint64(r.width * 4)
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		if y != rect.Min.Y {
			if off > math.MaxUint64-stride {
				return
			}
			off += stride
		}
		row := r.pixels.Pix[r.pixels.PixOffset(rect.Min.X, y):][:rect.Dx()*4]
		clear(row)
		start := sort.Search(len(r.backing), func(i int) bool { b := r.backing[i]; return b.start+uint64(b.length) > off })
		copied := 0
		for _, p := range r.backing[start:] {
			delta := off + uint64(copied) - p.start
			n := min(uint64(len(row)-copied), uint64(p.length)-delta)
			if n > 0 {
				if b, ok := memory(m, uint64(p.addr)+delta, n); ok {
					copy(row[copied:], b)
				}
				copied += int(n)
			}
			if copied == len(row) {
				break
			}
		}
		ch := r.channels
		for i := 0; i < len(row); i += 4 {
			px := row[i : i+4]
			px[0], px[1], px[2], px[3] = px[ch[0]], px[ch[1]], px[ch[2]], 255
		}
	}
}
func (v *Device) frame(reuse *image.NRGBA) *image.NRGBA {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.scan == nil {
		return nil
	}
	rect := image.Rectangle{Max: v.crop.Size()}
	if reuse == nil || reuse.Bounds() != rect {
		reuse = image.NewNRGBA(rect)
	}
	if v.scan.native {
		r := v.scan
		if e := v.renderer.Read(context.Background(), r.id, uint32(v.crop.Min.X), uint32(v.crop.Min.Y), uint32(rect.Dx()), uint32(rect.Dy()), reuse.Pix); e != nil {
			return nil
		}
		c := r.channels
		for i := 0; i < len(reuse.Pix); i += 4 {
			p := reuse.Pix[i : i+4]
			p[0], p[1], p[2], p[3] = p[c[0]], p[c[1]], p[c[2]], 255
		}
		return reuse
	}
	p := v.scan.pixels
	for y := range rect.Dy() {
		off := p.PixOffset(v.crop.Min.X, v.crop.Min.Y+y)
		copy(reuse.Pix[y*reuse.Stride:], p.Pix[off:off+rect.Dx()*4])
	}
	return reuse
}
func vblank(h int) int        { return max(15, int(math.Ceil(.0276*float64(h+3)/.9724))) }
func pixelClock(w, h int) int { return ((w+160)*(h+vblank(h))*60 + 5000) / 10000 }
func fitSize(s display.Size) display.Size {
	w, h := s.Width, s.Height
	if w <= 0 {
		w = 640
	}
	if h <= 0 {
		h = 480
	}
	if w > 4095 || h > 4095 {
		k := min(4095/float64(w), 4095/float64(h))
		w, h = int(math.Round(float64(w)*k)), int(math.Round(float64(h)*k))
	}
	w, h = max(64, w), max(64, h)
	for pixelClock(w, h) > 65535 {
		w, h = max(64, w*99/100), max(64, h*99/100)
	}
	return display.Size{Width: w, Height: h}
}
func edid(size display.Size) []byte {
	w, h := size.Width, size.Height
	var b [128]byte
	copy(b[:], []byte{0, 255, 255, 255, 255, 255, 255, 0, 0x55, 0xcb, 1})
	b[16], b[17], b[18], b[19], b[20] = 1, 36, 1, 4, 0xa5
	b[23], b[24] = 120, 6
	copy(b[25:], []byte{0xee, 0x91, 0xa3, 0x54, 0x4c, 0x99, 0x26, 0x0f, 0x50, 0x54})
	for i := 38; i < 54; i++ {
		b[i] = 1
	}
	vb := vblank(h)
	d := b[54:]
	le.PutUint16(d, uint16(pixelClock(w, h)))
	d[2], d[3], d[4] = byte(w), 160, byte(w>>8<<4)
	d[5], d[6], d[7] = byte(h), byte(vb), byte((h>>8)<<4|vb>>8)
	d[8], d[9], d[10], d[17] = 48, 32, 0x36, 0x1a
	b[75] = 0xfc
	copy(b[77:90], "unkernel\n    ")
	b[93], b[111] = 0x10, 0x10
	for _, v := range b[:127] {
		b[127] -= v
	}
	return b[:]
}
