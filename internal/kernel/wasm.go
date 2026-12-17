// Package kernel runs unkernel's wasm32 Linux kernel on a Go host.
package kernel

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

var magic = []byte{0, 97, 115, 109, 1, 0, 0, 0}

func leb(n uint32) []byte { return binary.AppendUvarint(nil, uint64(n)) }
func str(s string) []byte { return append(leb(uint32(len(s))), s...) }
func sec(id byte, data []byte) []byte {
	return append(append([]byte{id}, leb(uint32(len(data)))...), data...)
}
func module(ss ...[]byte) []byte {
	b := append([]byte(nil), magic...)
	for _, s := range ss {
		b = append(b, s...)
	}
	return b
}
func readField(b []byte) (field, rest []byte, err error) {
	v, l := binary.Uvarint(b)
	if l <= 0 || v > uint64(len(b)-l) {
		return nil, nil, io.ErrUnexpectedEOF
	}
	return b[l : l+int(v)], b[l+int(v):], nil
}

// Section returns a custom section, or nil when absent.
func Section(wasm []byte, name string) ([]byte, error) {
	if !bytes.HasPrefix(wasm, magic) {
		return nil, errors.New("invalid WebAssembly header")
	}
	b := wasm[8:]
	for len(b) > 0 {
		id := b[0]
		field, rest, e := readField(b[1:])
		if e != nil {
			return nil, e
		}
		b = rest
		if id == 0 {
			n, p, e := readField(field)
			if e != nil {
				return nil, e
			}
			if string(n) == name {
				return p, nil
			}
		}
	}
	return nil, nil
}
func memoryModule(pages uint32, shared bool) []byte {
	flag := byte(1)
	if shared {
		flag = 3
	}
	typ := append([]byte{1, flag}, leb(pages)...)
	typ = append(typ, leb(pages)...)
	ex := append([]byte{1}, str("memory")...)
	ex = append(ex, 2, 0)
	return module(sec(5, typ), sec(7, ex))
}

// inspectImports reads the memory descriptor and the two host function indices
// needed by the SMP runtime. Kernel imports are functions and one linear memory.
func inspectImports(wasm []byte) (shared, smp bool, count, yield uint32, err error) {
	if !bytes.HasPrefix(wasm, magic) {
		err = errors.New("invalid WebAssembly header")
		return
	}
	for b := wasm[len(magic):]; len(b) > 0; {
		id := b[0]
		p, next, e := readField(b[1:])
		if e != nil {
			err = e
			return
		}
		b = next
		if id != 2 {
			continue
		}
		r := wasmReader{b: p}
		for n := r.uint(); n > 0 && r.err == nil; n-- {
			mod, name := r.name(), r.name()
			switch r.byte() {
			case 0:
				if mod == "unkernel" && name == "wasm_cpu_start" {
					smp = true
				}
				if mod == "wasi_snapshot_preview1" && name == "sched_yield" {
					yield = count
				}
				r.uint()
				count++
			case 2:
				flags := r.uint()
				if flags&4 != 0 {
					err = errors.New("kernel requires an unlowered 64-bit Wasm memory")
					return
				}
				shared = flags&2 != 0
				r.uint()
				if flags&1 != 0 {
					r.uint()
				}
			default:
				err = errors.New("unsupported kernel import kind")
				return
			}
		}
		err = r.err
		return
	}
	err = errors.New("missing wasm import section")
	return
}

type wasmReader struct {
	b   []byte
	err error
}

func (r *wasmReader) byte() byte {
	if len(r.b) == 0 {
		r.err = io.ErrUnexpectedEOF
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}
func (r *wasmReader) uint() uint32 {
	v, n := binary.Uvarint(r.b)
	if n <= 0 || v > 1<<32-1 {
		r.err = errors.New("invalid wasm u32")
		r.b = nil
		return 0
	}
	r.b = r.b[n:]
	return uint32(v)
}
func (r *wasmReader) take(n uint32) []byte {
	if uint64(n) > uint64(len(r.b)) {
		r.err = io.ErrUnexpectedEOF
		r.b = nil
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}
func (r *wasmReader) name() string { return string(r.take(r.uint())) }
func (r *wasmReader) leb() {
	for r.byte()&128 != 0 {
	}
}

func (r *wasmReader) locals() (count uint64) {
	for n := r.uint(); n > 0 && r.err == nil; n-- {
		count += uint64(r.uint())
		r.byte()
	}
	return count
}

func (r *wasmReader) skipImmediate(op byte) {
	switch {
	case op <= 1 || op == 5 || op == 11 || op == 15 || op == 26 || op == 27 || op >= 0x45 && op <= 0xc4 || op == 0xd1:
	case op >= 2 && op <= 4 || op == 0x0c || op == 0x0d || op == 0x10 || op == 0x12 || op >= 0x20 && op <= 0x26 || op == 0x3f || op == 0x40 || op == 0x41 || op == 0x42 || op == 0xd0 || op == 0xd2:
		r.leb()
	case op == 14:
		for n := r.uint(); n > 0 && r.err == nil; n-- {
			r.leb()
		}
		r.leb()
	case op == 17 || op == 19:
		r.leb()
		r.leb()
	case op == 28:
		r.take(r.uint())
	case op >= 0x28 && op <= 0x3e:
		r.leb()
		r.leb()
	case op == 0x43:
		r.take(4)
	case op == 0x44:
		r.take(8)
	case op == 0xfc:
		s := r.uint()
		switch {
		case s <= 7:
		case s == 8 || s == 10 || s == 12 || s == 14:
			r.leb()
			r.leb()
		case s <= 17:
			r.leb()
		default:
			r.err = fmt.Errorf("unsupported bulk opcode %d", s)
		}
	case op == 0xfd:
		sub := r.uint()
		switch {
		case sub < 12 || sub == 92 || sub == 93:
			r.leb()
			r.leb()
		case sub == 12 || sub == 13:
			r.take(16)
		case sub >= 21 && sub <= 34:
			r.byte()
		case sub >= 84 && sub <= 91:
			r.leb()
			r.leb()
			r.byte()
		case sub > 0x113:
			r.err = fmt.Errorf("unsupported SIMD opcode %d", sub)
		}
	default:
		r.err = fmt.Errorf("unsupported instruction %#x", op)
	}
}
