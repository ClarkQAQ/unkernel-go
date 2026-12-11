// Package video implements the kwva v5 guest video protocol.
package video

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

type bits struct {
	data  []byte
	count int
}

func (b *bits) put(x, n int) {
	for i := n - 1; i >= 0; i-- {
		if b.count%8 == 0 {
			b.data = append(b.data, 0)
		}
		b.data[len(b.data)-1] |= byte((x>>i)&1) << uint(7-b.count%8)
		b.count++
	}
}
func (b *bits) ue(x int) {
	n := 0
	for a := x + 1; a > 0; a >>= 1 {
		n++
	}
	b.put(0, n-1)
	b.put(x+1, n)
}
func (b *bits) se(x int) {
	if x > 0 {
		b.ue(2*x - 1)
	} else {
		b.ue(-2 * x)
	}
}
func (b *bits) nal(header byte) []byte {
	b.put(1, 1)
	return append([]byte{0, 0, 0, 1}, escapeNAL(header, b.data)...)
}
func escapeNAL(header byte, data []byte) []byte {
	out := []byte{header}
	zeros := 0
	for _, v := range data {
		if zeros == 2 && v <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, v)
		if v == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// sliceIDs reads first_mb_in_slice, slice_type and pic_parameter_set_id.
func sliceIDs(nal []byte) ([3]int, error) {
	r := pictureBits{data: rbspBytes(nal[:min(32, len(nal))])}
	ids := [3]int{r.ue(), r.ue(), r.ue()}
	if r.bad {
		return ids, errors.New("short H.264 slice header")
	}
	return ids, nil
}
func rbspBytes(data []byte) []byte {
	if !bytes.Contains(data, []byte{0, 0, 3}) {
		return data
	}
	raw := make([]byte, 0, len(data))
	zeros := 0
	for _, v := range data {
		if zeros == 2 && v == 3 {
			zeros = 0
			continue
		}
		raw = append(raw, v)
		if v == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return raw
}

type h264Slice struct {
	data                   []byte
	pps, l0, l1, kind, end int
}

func accessUnit(profile string, desc [][3]int, blob []byte, width, height int) ([]byte, bool, error) {
	var pic, params, iq []byte
	var paramSize int
	var slices []h264Slice
	for _, d := range desc {
		kind, size, num := d[0], d[1], d[2]
		if size <= 0 || num <= 0 || num > len(blob)/size {
			return nil, false, errors.New("invalid VA buffer length")
		}
		data := blob[:size*num]
		blob = blob[len(data):]
		switch kind {
		case 0:
			pic = data
		case 1:
			iq = data
		case 4:
			if size < 28 {
				return nil, false, errors.New("short H.264 slice parameter")
			}
			params = data
			paramSize = size
		case 5:
			if len(params) == 0 {
				return nil, false, errors.New("missing H.264 slice parameters")
			}
			total := 0
			for len(params) > 0 {
				p := params[:paramSize]
				params = params[paramSize:]
				n := int(binary.LittleEndian.Uint32(p))
				off := int(binary.LittleEndian.Uint32(p[4:]))
				if n > len(data)-off || n > len(data)-total || binary.LittleEndian.Uint32(p[8:]) != 0 {
					return nil, false, errors.New("incomplete H.264 slice")
				}
				total += n
				nal := data[off : off+n]
				nal = bytes.TrimPrefix(nal, []byte{0, 0, 0, 1})
				nal = bytes.TrimPrefix(nal, []byte{0, 0, 1})
				if len(nal) < 2 || (nal[0]&31 != 1 && nal[0]&31 != 5) {
					return nil, false, errors.New("invalid H.264 VCL NAL unit")
				}
				ids, err := sliceIDs(nal[1:])
				if err != nil {
					return nil, false, err
				}
				if ids[1] > 9 || ids[1]%5 > 2 || ids[1]%5 == 1 && profile == "h264.cb" || ids[2] > 255 {
					return nil, false, errors.New("unsupported H.264 slice type or parameter set")
				}
				if ids[0] != int(binary.LittleEndian.Uint16(p[14:])) || ids[1]%5 != int(p[16])%5 {
					return nil, false, errors.New("VA H.264 slice header mismatch")
				}
				slices = append(slices, h264Slice{nal, ids[2], int(p[18]), int(p[19]), ids[1] % 5, int(binary.LittleEndian.Uint16(p[12:])) - 8})
			}
		}
	}
	if len(blob) != 0 || len(slices) == 0 || len(pic) < 640 {
		return nil, false, errors.New("incomplete H.264 picture")
	}
	le := binary.LittleEndian
	seq, flags := int(le.Uint32(pic[620:])), int(le.Uint32(pic[632:]))
	wmb, hmb := int(le.Uint16(pic[612:]))+1, int(le.Uint16(pic[614:]))+1
	poc := (seq >> 12) & 3
	if pic[616] != 0 || pic[617] != 0 || pic[624] != 0 || (seq&7) != 1 || seq&16 == 0 || flags&32 != 0 || profile == "h264.cb" && flags&31 != 0 || profile == "h264.main" && flags&16 != 0 || poc != 0 && poc != 2 || width > 16*wmb || height > 16*hmb || 16*wmb-width > 15 || 16*hmb-height > 15 || (width|height)&1 != 0 {
		return nil, false, fmt.Errorf("unsupported progressive 8-bit H.264 picture (%dx%d)", width, height)
	}
	var s, p bits
	switch profile {
	case "h264.cb":
		s.put(66, 8)
		s.put(0xc0, 8)
	case "h264.main":
		s.put(77, 8)
		s.put(0x40, 8)
	case "h264.high":
		s.put(100, 8)
		s.put(0, 8)
	default:
		return nil, false, errors.New("unknown H.264 profile")
	}
	s.put(51, 8)
	s.ue(0)
	if profile == "h264.high" {
		s.ue(1)
		s.ue(0)
		s.ue(0)
		s.put(0, 2)
	}
	s.ue((seq >> 8) & 15)
	s.ue(poc)
	if poc == 0 {
		s.ue((seq >> 14) & 15)
	}
	s.ue(int(pic[618]))
	s.put(seq>>3, 1)
	s.ue(wmb - 1)
	s.ue(hmb - 1)
	s.put(1, 1)
	s.put(seq>>6, 1)
	if width != 16*wmb || height != 16*hmb {
		s.put(1, 1)
		s.ue(0)
		s.ue((16*wmb - width) / 2)
		s.ue(0)
		s.ue((16*hmb - height) / 2)
	} else {
		s.put(0, 1)
	}
	s.put(0, 1)
	first := slices[0]
	p.ue(first.pps)
	p.ue(0)
	p.put(flags, 1)
	p.put(flags>>7, 1)
	p.ue(0)
	p.ue(0)
	p.ue(0)
	p.put(flags>>1, 1)
	p.put(flags>>2, 2)
	p.se(int(int8(pic[628])))
	p.se(int(int8(pic[629])))
	p.se(int(int8(pic[630])))
	p.put(flags>>8, 1)
	p.put(flags>>6, 1)
	p.put(flags>>9, 1)
	if profile == "h264.high" {
		p.put(flags>>4, 1)
		writeScaling(&p, iq, flags&16 != 0)
		p.se(int(int8(pic[631])))
	}
	out := s.nal(0x67)
	out = append(out, p.nal(0x68)...)
	for _, sl := range slices {
		if sl.pps != first.pps {
			return nil, false, errors.New("inconsistent H.264 PPS id")
		}
		out = append(out, 0, 0, 0, 1)
		data, err := explicitRefs(sl, seq, flags)
		if err != nil {
			return nil, false, err
		}
		out = append(out, data...)
	}
	return out, first.data[0]&31 == 5, nil
}

// VA supplies the active reference counts for each slice. Keep a fixed PPS
// across pictures so the native decoder can retain reference frames.
func explicitRefs(sl h264Slice, seq, flags int) ([]byte, error) {
	if sl.kind == 2 || sl.l0 == 0 && (sl.kind != 1 || sl.l1 == 0) {
		return sl.data, nil
	}
	raw := rbspBytes(sl.data[1:])
	r := pictureBits{data: raw}
	r.ue()
	r.ue()
	r.ue()
	r.read(4 + ((seq >> 8) & 15))
	if sl.data[0]&31 == 5 {
		r.ue()
	}
	if (seq>>12)&3 == 0 {
		r.read(4 + ((seq >> 14) & 15))
		if flags&128 != 0 {
			r.ue()
		}
	}
	if flags&512 != 0 {
		r.ue()
	}
	if sl.kind == 1 {
		r.read(1)
	}
	override := r.at
	has := r.read(1)
	if r.bad || sl.l0 > 31 || sl.l1 > 31 {
		return nil, errors.New("invalid H.264 reference header")
	}
	if has != 0 {
		return sl.data, nil
	}
	var b bits
	copyRange := func(a, z int) {
		for ; a < z; a++ {
			b.put(int(raw[a/8]>>(7-a%8)), 1)
		}
	}
	copyRange(0, override)
	b.put(1, 1)
	b.ue(sl.l0)
	if sl.kind == 1 {
		b.ue(sl.l1)
	}
	if flags&1 != 0 {
		if sl.end < r.at || sl.end > len(raw)*8 {
			return nil, errors.New("invalid H.264 CABAC header offset")
		}
		copyRange(r.at, sl.end)
		for b.count%8 != 0 {
			b.put(1, 1)
		}
		b.data = append(b.data, raw[(sl.end+7)/8:]...)
	} else {
		copyRange(r.at, len(raw)*8)
	}
	return escapeNAL(sl.data[0], b.data), nil
}

type pictureBits struct {
	data []byte
	at   int
	bad  bool
}

func (r *pictureBits) read(n int) int {
	if r.at+n > len(r.data)*8 {
		r.bad = true
		return 0
	}
	x := 0
	for range n {
		x = x*2 + int((r.data[r.at/8]>>(7-r.at%8))&1)
		r.at++
	}
	return x
}
func (r *pictureBits) ue() int {
	n := 0
	for !r.bad && r.read(1) == 0 {
		n++
		if n > 24 {
			r.bad = true
			return 0
		}
	}
	return 1<<n - 1 + r.read(n)
}
func writeScaling(b *bits, iq []byte, transform8 bool) {
	count := 6
	if transform8 {
		count = 8
	}
	want := 96
	if transform8 {
		want = 224
	}
	present := false
	if len(iq) >= want {
		for _, scale := range iq[:want] {
			if scale == 0 {
				present = false
				break
			}
			if scale != 16 {
				present = true
			}
		}
	}
	if !present {
		b.put(0, 1)
		return
	}
	b.put(1, 1)
	for i := 0; i < count; i++ {
		n := 4
		if i >= 6 {
			n = 8
		}
		table := iq[:n*n]
		iq = iq[n*n:]
		b.put(1, 1)
		prev := 8
		for diag := 0; diag < 2*n-1; diag++ {
			lo, hi := max(0, diag-n+1), min(n-1, diag)
			for j := lo; j <= hi; j++ {
				y := j
				if diag%2 == 0 {
					y = lo + hi - j
				}
				v := int(table[y*n+diag-y])
				b.se(int(int8(v - prev)))
				prev = v
			}
		}
	}
}
