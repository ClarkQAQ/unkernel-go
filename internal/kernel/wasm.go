// Package kernel runs unkernel's wasm32 Linux kernel on a Go host.
package kernel

import (
	"bytes"
	"encoding/binary"
	"errors"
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
