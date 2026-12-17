package kernel

import (
	"bytes"
	"errors"
)

// wazero waits indefinitely inside memory.atomic.wait on an idle secondary CPU,
// even after its context is cancelled. Keep the Wasm wait/notify queue intact
// and yield to the host between 50 ms slices of long waits. Existing function
// and type indices stay unchanged, including the guest JIT's indirect slots.
func interruptibleWaits(wasm []byte, imports, yield uint32) ([]byte, error) {
	var ids []byte
	var sections [][]byte
	for b := wasm[len(magic):]; len(b) != 0; {
		id := b[0]
		p, r, e := readField(b[1:])
		if e != nil {
			return nil, e
		}
		ids = append(ids, id)
		sections = append(sections, p)
		b = r
	}
	var nt, nf uint32
	for i, id := range ids {
		r := wasmReader{b: sections[i]}
		n := r.uint()
		switch id {
		case 1:
			nt = n
		case 3:
			nf = n
		default:
			continue
		}
		if r.err != nil {
			return nil, r.err
		}
	}
	type hook struct {
		op     byte
		memarg []byte
	}
	hooks := []hook{}
	for i, id := range ids {
		if id != 10 {
			continue
		}
		r := wasmReader{b: sections[i]}
		n := r.uint()
		if n != nf {
			return nil, errors.New("inconsistent kernel function count")
		}
		var code bytes.Buffer
		code.Grow(len(r.b) + 256)
		for range n {
			size := r.uint()
			b := r.take(size)
			if r.err != nil {
				return nil, r.err
			}
			if bytes.Contains(b, []byte{0xfe, 1}) || bytes.Contains(b, []byte{0xfe, 2}) {
				body, e := walkWaits(b, func(op byte, memarg []byte) []byte {
					index := -1
					for j, h := range hooks {
						if h.op == op && bytes.Equal(h.memarg, memarg) {
							index = j
							break
						}
					}
					if index < 0 {
						index = len(hooks)
						hooks = append(hooks, hook{op, memarg})
					}
					return append([]byte{0x10}, leb(imports+nf+uint32(index))...)
				})
				if e != nil {
					return nil, e
				}
				b = body
			}
			code.Write(leb(uint32(len(b))))
			code.Write(b)
		}
		for _, h := range hooks {
			b := waitBody(h.op, h.memarg, yield)
			code.Write(leb(uint32(len(b))))
			code.Write(b)
		}
		sections[i] = append(leb(n+uint32(len(hooks))), code.Bytes()...)
	}
	for i, id := range ids {
		if id != 1 && id != 3 {
			continue
		}
		r := wasmReader{b: sections[i]}
		n := r.uint()
		b := append(leb(n+uint32(len(hooks))), r.b...)
		for j, h := range hooks {
			if id == 1 {
				expected := byte(0x7f)
				if h.op == 2 {
					expected = 0x7e
				}
				b = append(b, 0x60, 3, 0x7f, expected, 0x7e, 1, 0x7f)
			} else {
				b = append(b, leb(nt+uint32(j))...)
			}
		}
		sections[i] = b
	}
	var out bytes.Buffer
	out.Grow(len(wasm) + 2048)
	out.Write(magic)
	for i, id := range ids {
		out.WriteByte(id)
		out.Write(leb(uint32(len(sections[i]))))
		out.Write(sections[i])
	}
	return out.Bytes(), nil
}

// Walk the integer, atomic and bulk-memory instructions emitted by the upstream
// SMP kernel. Only bodies containing a prospective wait are decoded.
func walkWaits(b []byte, patch func(byte, []byte) []byte) ([]byte, error) {
	r := wasmReader{b: b}
	r.locals()
	last := 0
	var out []byte
	for len(r.b) > 0 && r.err == nil {
		pos := len(b) - len(r.b)
		op := r.byte()
		if op != 0xfe {
			r.skipImmediate(op)
			continue
		}

		s := r.uint()
		if s == 3 {
			r.byte()
			continue
		}
		start := len(b) - len(r.b)
		r.leb()
		r.leb()
		end := len(b) - len(r.b)
		if s == 1 || s == 2 {
			out = append(out, b[last:pos]...)
			out = append(out, patch(byte(s), b[start:end])...)
			last = end
		}
	}
	if r.err != nil {
		return nil, r.err
	}
	if last == 0 {
		return b, nil
	}
	return append(out, b[last:]...), nil
}
func waitBody(op byte, memarg []byte, yield uint32) []byte {
	// (address, expected, timeout) -> status; local 3 stores the wait result.
	const quantum = 50000000
	q := append([]byte{0x42}, leb(quantum)...)
	b := []byte{1, 1, 0x7f, 0x03, 0x40, 0x20, 0, 0x20, 1, 0x20, 2}
	b = append(b, q...)
	b = append(b, 0x20, 2)
	b = append(b, q...)
	b = append(b, 0x58, 0x1b, 0xfe, op)
	b = append(b, memarg...)
	// Return immediately on notify/mismatch or when the caller's timeout expired.
	b = append(b, 0x22, 3, 0x41, 2, 0x47, 0x20, 2)
	b = append(b, q...)
	b = append(b, 0x58, 0x72, 0x04, 0x40, 0x20, 3, 0x0f, 0x0b)
	// Preserve indefinite negative timeouts and reduce finite ones by a slice.
	b = append(b, 0x20, 2, 0x42, 0, 0x59, 0x04, 0x40, 0x20, 2)
	b = append(b, q...)
	b = append(b, 0x7d, 0x21, 2, 0x0b)
	if yield != ^uint32(0) {
		b = append(b, 0x10)
		b = append(b, leb(yield)...)
		b = append(b, 0x1a)
	}
	return append(b, 0x0c, 0, 0x0b, 0x00, 0x0b)
}

// PrepareProgramMemory makes waits in a WASI program cancellable at loop boundaries.
// Call it for programs importing env.memory after validating the module.
func PrepareProgramMemory(wasm []byte) ([]byte, bool, error) {
	shared, _, imports, _, err := inspectImports(wasm)
	if err != nil || !shared {
		return wasm, shared, err
	}
	b, err := interruptibleWaits(wasm, imports, ^uint32(0))
	return b, true, err
}
