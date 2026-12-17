package wayland

import (
	"errors"
	"fmt"
	"image"
	"image/draw"
	"io"
)

var badFrame = errors.New("invalid wland STREAM frame")

func frameLength(b []byte) (int, error) {
	read := func(off int64) int64 {
		if off < 0 || off+4 > int64(len(b)) {
			return -1
		}
		return int64(le.Uint32(b[off:]))
	}
	var n int64
	switch b[0] {
	case 1, 0x0c:
		k := read(5)
		if k < 0 {
			return 0, badFrame
		}
		n = 9 + k
	case 3, 4:
		n = 5
	case 5:
		k := read(9)
		if k < 0 {
			return 0, badFrame
		}
		fd := read(13 + k)
		if fd < 0 {
			return 0, badFrame
		}
		n = 17 + k + fd
	case 6:
		n = 13
	case 2, 7:
		count := read(17)
		if count < 0 {
			return 0, badFrame
		}
		rectEnd := 21 + count*16
		if rectEnd > int64(len(b)) {
			return 0, badFrame
		}
		if b[0] == 7 {
			k := read(rectEnd + 4)
			if k < 0 {
				return 0, badFrame
			}
			n = rectEnd + 8 + k
			break
		}
		n = rectEnd
		for off := int64(21); off < rectEnd; off += 16 {
			w, h := read(off+8), read(off+12)
			if w == 0 || h == 0 || w > int64(len(b))/4/h {
				return 0, badFrame
			}
			n += w * h * 4
			if n > int64(len(b)) {
				return 0, badFrame
			}
		}
	case 8:
		k := read(13)
		if k < 0 {
			return 0, badFrame
		}
		n = 17 + k
	case 9, 0xb, 0x12:
		n = 9
	case 0xa:
		k, count := read(21), read(13)
		if k < 0 || count < 0 {
			return 0, badFrame
		}
		n = 25 + k + 16*count
	default:
		return 0, fmt.Errorf("unexpected wland STREAM type %#x", b[0])
	}
	if n <= 0 || n > int64(len(b)) {
		return 0, badFrame
	}
	return int(n), nil
}
func (c *Compositor) message(b []byte) error {
	ptr, e := c.call("alloc", uint64(len(b)))
	if e != nil {
		return e
	}
	if ptr == 0 {
		return errors.New("wland alloc failed")
	}
	defer c.call("free", uint64(ptr), uint64(len(b)))
	if !c.mod.Memory().Write(ptr, b) {
		return badFrame
	}
	for len(b) > 0 {
		n, e := frameLength(b)
		if e != nil {
			return e
		}
		f := b[:n]
		switch f[0] {
		case 2:
			e = c.copyBuffer(f)
		case 7:
			var dec uint32
			dec, e = c.call("decode_buffer", uint64(ptr), uint64(n))
			if e == nil {
				if dec == 0 {
					return badFrame
				}
				rectEnd := uint64(21) + uint64(le.Uint32(f[17:]))*16
				raw := rectEnd + uint64(le.Uint32(f[rectEnd:]))
				if raw > 256<<20 {
					return badFrame
				}
				decoded, ok := c.mod.Memory().Read(dec, uint32(raw))
				if !ok {
					return badFrame
				}
				e = c.copyBuffer(decoded)
			}
		case 0xa:
			e = c.commit(ptr, n)
		default:
			_, e = c.call("on_frame", uint64(ptr), uint64(n))
		}
		if e != nil {
			return e
		}
		b = b[n:]
		ptr += uint32(n)
	}
	dirty, e := c.call("take_positions_dirty")
	if e != nil {
		return e
	}
	if dirty != 0 {
		for id, s := range c.surfaces {
			c.geometry(id, s)
		}
		c.signal()
	}
	return nil
}
func sizeOK(w, h int) bool { return w > 0 && h > 0 && int64(w) <= int64(256<<20)/4/int64(h) }
func (s *surface) buffer(w, h int) *image.RGBA {
	s.GPU = false
	s.damage = image.Rectangle{}
	if s.img == nil || s.Width != w || s.Height != h {
		s.img = image.NewRGBA(image.Rect(0, 0, w, h))
		s.damage = s.img.Rect
	}
	s.Width = w
	s.Height = h
	return s.img
}
func (c *Compositor) geometry(id ID, s *surface) {
	get := func(name string) int {
		v, _ := c.call("surface_"+name, uint64(id.Conn), uint64(id.Surface))
		return int(int32(v))
	}
	s.Root, s.Parent = uint32(get("root")), uint32(get("parent"))
	s.X, s.Y, s.Z = get("abs_x"), get("abs_y"), get("z")
	s.Scale, s.ViewWidth, s.ViewHeight = get("scale"), get("view_w"), get("view_h")
}
func (c *Compositor) presented(s *surface) error {
	_, e := c.call("note_buffer_size", uint64(s.Conn), uint64(s.ID.Surface), uint64(s.Width), uint64(s.Height))
	if e != nil {
		return e
	}
	c.geometry(s.ID, s)
	s.Generation++
	c.signal()
	return nil
}
func (c *Compositor) copyBuffer(b []byte) error {
	if len(b) < 21 {
		return badFrame
	}
	id := ID{le.Uint32(b[1:]), le.Uint32(b[5:])}
	w, h := int(le.Uint32(b[9:])), int(le.Uint32(b[13:]))
	count := int(le.Uint32(b[17:]))
	if !sizeOK(w, h) || count < 0 || count > (len(b)-21)/16 {
		return badFrame
	}
	s := c.get(id)
	dst := s.buffer(w, h)
	pixels := b[21+16*count:]
	for i := 0; i < count; i++ {
		r := b[21+i*16:]
		x, y := int(int32(le.Uint32(r))), int(int32(le.Uint32(r[4:])))
		rw, rh := int(int32(le.Uint32(r[8:]))), int(int32(le.Uint32(r[12:])))
		if x < 0 || y < 0 || rw <= 0 || rh <= 0 || rw > w-x || rh > h-y || len(pixels) < 4*rw*rh {
			return badFrame
		}
		s.damage = s.damage.Union(image.Rect(x, y, x+rw, y+rh))
		for row := 0; row < rh; row++ {
			copy(dst.Pix[dst.PixOffset(x, y+row):], pixels[:4*rw])
			pixels = pixels[4*rw:]
		}
	}
	return c.presented(s)
}
func (c *Compositor) commit(ptr uint32, n int) error {
	notice, e := c.call("commit_notice", uint64(ptr), uint64(n))
	if e != nil {
		return e
	}
	if notice == 0 {
		return badFrame
	}
	b, ok := c.mod.Memory().Read(notice, 14*4)
	if !ok {
		return badFrame
	}
	var words [14]uint32
	for i := range words {
		words[i] = le.Uint32(b[i*4:])
	}
	id := ID{words[0], words[1]}
	serial := words[2]
	count := words[4]
	if uint64(count)*16 > 256<<20 {
		return badFrame
	}
	rects, ok := c.mod.Memory().Read(notice+56, count*16)
	if !ok {
		return badFrame
	}
	var pe error
	switch words[3] {
	case 1:
		pe = c.commitSHM(id, words, rects)
	case 2, 3:
		ref := GPURef{ID: uint64(words[5]), Width: words[6], Height: words[7], Format: words[8], Flags: words[9], Offset: words[10], Stride: words[11], Modifier: uint64(words[13])<<32 | uint64(words[12])}
		if words[3] == 3 {
			ref = GPURef{External: true, ID: uint64(words[6])<<32 | uint64(words[5]), Width: words[7], Height: words[8], Format: words[9], Flags: words[10]}
		}
		s := c.get(id)
		if pe = c.readGPU(s, ref, rects); pe == nil {
			pe = c.presented(s)
		}
	}
	if pe != nil {
		c.log("surface %v commit %d: %v", id, serial, pe)
	}
	_, e = c.call("commit_ack", uint64(id.Conn), uint64(serial))
	return e
}

func damageRect(p []byte) image.Rectangle {
	x, y := int(int32(le.Uint32(p))), int(int32(le.Uint32(p[4:])))
	w, h := int(int32(le.Uint32(p[8:]))), int(int32(le.Uint32(p[12:])))
	return image.Rect(x, y, x+w, y+h)
}

func (c *Compositor) readGPU(s *surface, ref GPURef, rects []byte) error {
	w, h := int(ref.Width), int(ref.Height)
	if !sizeOK(w, h) {
		return badFrame
	}
	wasGPU := s.GPU
	dst := s.buffer(w, h)
	if c.cfg.ReadGPU != nil {
		// A new surface, a switch from SHM, or a failed read needs a full frame.
		if !wasGPU || len(rects) == 0 {
			s.damage = dst.Rect
		}
		for len(rects) >= 16 && s.damage != dst.Rect {
			s.damage = s.damage.Union(damageRect(rects).Intersect(dst.Rect))
			rects = rects[16:]
		}
		if !s.damage.Empty() {
			if err := c.cfg.ReadGPU(ref, dst, s.damage); err != nil {
				s.img = nil
				return err
			}
		}
	} else {
		if c.cfg.ResolveGPU == nil {
			return badFrame
		}
		img := c.cfg.ResolveGPU(ref)
		if img == nil {
			s.img = nil
			return badFrame
		}
		draw.Draw(dst, dst.Rect, img, img.Bounds().Min, draw.Src)
		s.damage = dst.Rect
	}
	s.GPU = true
	return nil
}

func (c *Compositor) commitSHM(id ID, words [14]uint32, rects []byte) error {
	f := c.handles[ID{id.Conn, words[5]}]
	if f == nil {
		return errors.New("missing kwshm handle")
	}
	base := int64(words[6])
	w, h, stride := int(words[7]), int(words[8]), int(words[9])
	if !sizeOK(w, h) || stride < w*4 {
		return badFrame
	}
	info, e := f.Info()
	if e != nil {
		return e
	}
	if int64(h)*int64(stride) > info.Size-base {
		return io.ErrUnexpectedEOF
	}
	s := c.get(id)
	isNew := s.img == nil || s.Width != w || s.Height != h
	dst := s.buffer(w, h)
	opaque := words[10] == 1
	apply := func(r image.Rectangle) error {
		r = r.Intersect(dst.Rect)
		if r.Empty() {
			return nil
		}
		s.damage = s.damage.Union(r)
		rows := 1
		if r.Dx()*4 == stride && stride == dst.Stride {
			rows = r.Dy()
		}
		for y := r.Min.Y; y < r.Max.Y; y += rows {
			at := dst.PixOffset(r.Min.X, y)
			row := dst.Pix[at : at+r.Dx()*4*rows]
			if _, e := f.ReadAt(row, base+int64(y)*int64(stride)+int64(r.Min.X)*4); e != nil {
				return e
			}
			for i := 0; i < len(row); i += 4 {
				row[i], row[i+2] = row[i+2], row[i]
				if opaque {
					row[i+3] = 255
				}
			}
		}
		return nil
	}
	if isNew {
		e = apply(dst.Rect)
	} else {
		for len(rects) >= 16 && e == nil {
			e = apply(damageRect(rects))
			rects = rects[16:]
		}
	}
	if e != nil {
		s.img = nil
		return e
	}
	return c.presented(s)
}
