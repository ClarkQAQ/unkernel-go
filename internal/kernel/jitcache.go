package kernel

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strconv"

	"github.com/tetratelabs/wazero/api"
)

// kwemu's single-function regions encode the block descriptor and its decoded
// op number at each checked entry. Both change across boots, even for identical
// code. Bind them to the instance before publishing f in the shared table.
type jitBinding struct {
	offset, op uint32
}

func (b jitBinding) install(block api.Module, i int) {
	block.ExportedGlobal(strconv.Itoa(2 * i)).(api.MutableGlobal).Set(uint64(b.offset))
	block.ExportedGlobal(strconv.Itoa(2*i + 1)).(api.MutableGlobal).Set(uint64(b.op))
}

var (
	regionHeader = module(
		sec(1, vector([]byte{96, 4, 126, 126, 126, 126, 1, 126}, []byte{96, 3, 126, 126, 126, 1, 126})),
		sec(2, vector(importName("env", "memory", 2, 0, 0), importName("env", "table", 1, 112, 0, 0))),
		sec(3, vector([]byte{0})),
	)
	regionExport = exportName("f", 0, 0)
	regionPrefix = append(bytes.Clone(regionHeader), append(sec(7, vector(regionExport)), 10)...)
	opLoad       = []byte{0x20, 1, 0xa7, 0x28, 2}
	// jitcore.emitMembers reads cpu.jit.cur before entering its dispatch loop.
	currentMember = append([]byte{0x20, 1, 0xa7, 0x29, 3}, leb(0x8dd140)...)
)

// Match the two loads in jitcore.zig:checkedEntry. Offsets refer to the
// same descriptor's op (+32) and translation generation (+8).
func checkedEntry(r wasmReader) (jitBinding, int) {
	start := len(r.b)
	r.take(uint32(len(opLoad)))
	offset := r.uint()
	if offset < 32 || r.byte() != 0x41 {
		return jitBinding{}, 0
	}
	op, n := binary.Uvarint(r.b)
	if n <= 0 || n > 5 || op > 1<<31-1 || r.b[n-1]&0x40 != 0 {
		return jitBinding{}, 0
	}
	r.take(uint32(n))
	if !bytes.Equal(r.take(6), []byte{0x47, 0x20, 1, 0xa7, 0x29, 3}) || r.uint() != offset-24 || r.err != nil {
		return jitBinding{}, 0
	}
	return jitBinding{offset - 32, uint32(op)}, start - len(r.b)
}

const descriptorMask = 1<<23 - 1

func appendEntry(out []byte, index byte, address uint64, bounded bool) []byte {
	if bounded {
		// The earlier load proves u32(cpu) + mask + 36 fits memory.
		// Expose that bound to the compiler, including for dynamic offsets.
		out = append(out, 0x20, 1, 0x23, index, 0x42)
		out = append(out, leb(descriptorMask)...)
		out = append(out, 0x83, 0x7c, 0x22)
		out = binary.AppendUvarint(out, address)
		out = append(out, 0xa7)
	} else {
		// Wasm memory offsets don't wrap. Compute u64(u32(cpu)) + offset and
		// force the first load to trap on overflow. Reuse the checked address.
		out = append(out, 0x20, 1, 0xa7, 0xad, 0x23, index, 0x7c, 0x22)
		out = binary.AppendUvarint(out, address)
		out = append(out, 0xa7, 0x41, 0x7f, 0x20)
		out = binary.AppendUvarint(out, address)
		out = append(out, 0x42, 32, 0x88, 0x50, 0x1b)
	}
	out = append(out, 0x28, 2, 32, 0x23, index+1, 0x47, 0x20)
	out = binary.AppendUvarint(out, address)
	return append(out, 0xa7, 0x29, 3, 8)
}

// In kwemu's A64 ABI, parameter zero points to a kernel-owned kw_regs
// that does not alias guest pages. X0..X30 and SP are i64 locals 37..68.
// The single-CPU emitter loads them on entry and writes them back on exit.
// Keeping dozens of these locals live across br_table generates parallel
// copies on nearly every edge. Use kw_regs between basic blocks, keeping
// a local copy only for repeated accesses in the same straight-line run.
const xBase = 37

var (
	warmEntry   = []byte{0x20, 1, 0x50, 4, 0x40, 0x42, 0, 15, 11}
	savePC      = []byte{0x20, 0, 0xa7, 0x20, 4, 0x37, 3, 0x80, 2}
	registerOps = func() (ops [32]struct{ load, store []byte }) {
		for i := range ops {
			offset := leb(uint32(i * 8))
			ops[i].load = append([]byte{0x20, 0, 0xa7, 0x29, 3}, offset...)
			ops[i].store = append([]byte{0x20, 0, 0xa7, 0x20, xBase + byte(i), 0x37, 3}, offset...)
		}
		return
	}()
)

type registerUse struct {
	first, last int
	written     bool
}

type regionLocals struct {
	regs  [32]registerUse
	depth int
	skip  bool
}

func (l *regionLocals) record(op byte, r wasmReader, pc int) {
	switch op {
	case 2, 3, 4:
		l.depth++
	case 11:
		l.depth--
	case 0x10, 0x11: // Non-tail calls can observe intermediate values.
		l.skip = true
	case 0x20, 0x21, 0x22:
		before := len(r.b)
		local := r.uint()
		if local == 0 && op != 0x20 {
			l.skip = true
		}
		index := local - xBase
		if index >= uint32(len(l.regs)) {
			return
		}
		reg := &l.regs[index]
		if reg.last == 0 {
			if op == 0x21 && l.depth == 0 {
				reg.first = pc
			}
		} else if op != 0x20 {
			reg.written = true
		}
		if before-len(r.b) != 1 {
			reg.first = 0
		}
		reg.last = pc
	}
}

func (l *regionLocals) rewrite(code []byte, work *jitBuffers) []byte {
	if l.skip {
		return code
	}
	r := wasmReader{b: code}
	r.locals()
	if !bytes.HasPrefix(r.b, warmEntry) || !bytes.Contains(r.b, savePC) {
		return code
	}
	first := len(code)
	var high []byte
	var mapped uint32
	for i, reg := range l.regs {
		if reg.first == 0 || reg.first == reg.last {
			continue
		}
		ops := registerOps[i]
		if !bytes.HasSuffix(code[:reg.first], ops.load) || reg.written && !bytes.HasPrefix(code[reg.last-3:], ops.store) {
			continue
		}
		mapped |= 1 << i
		first = min(first, reg.first-len(ops.load))
		high = ops.load
	}
	if mapped == 0 {
		return code
	}
	out := slices.Grow(work.registers[:0], len(code)+512)
	last := 0
	var fresh uint32
	for len(r.b) > 0 && r.err == nil {
		pc := len(code) - len(r.b)
		op := r.byte()
		if op <= 0x13 { // Never forward across control flow.
			fresh = 0
		}
		if op != 0x20 && op != 0x21 && op != 0x22 {
			r.skipImmediate(op)
			continue
		}
		i := r.uint() - xBase
		if mapped&(1<<i) == 0 {
			continue
		}
		reg, ops := &l.regs[i], registerOps[i]
		switch {
		case pc == reg.first:
			start := pc - len(ops.load)
			out = append(out, code[last:start]...)
			if start == first {
				// Preserve the entry bounds check even on paths that
				// never reference the highest register.
				out = append(out, high...)
				out = append(out, 0x1a)
			}
		case op == 0x21 || op == 0x22:
			out = append(out, code[last:pc+2]...)
			out = append(out, ops.store...)
			fresh |= 1 << i
		case pc == reg.last && reg.written:
			out = append(out, code[last:pc-3]...)
			r.take(uint32(len(ops.store) - 5))
		case fresh&(1<<i) != 0:
			continue
		default:
			out = append(out, code[last:pc]...)
			out = append(out, ops.load...)
			out = append(out, 0x22, xBase+byte(i)) // local.tee
			fresh |= 1 << i
		}
		last = len(code) - len(r.b)
	}
	if r.err != nil {
		return code
	}
	work.registers = append(out, code[last:]...)
	return work.registers
}

// The compiler owns these buffers until CompileModule has decoded the
// module. The returned bindings are separate and live through installation.
type jitBuffers struct {
	source, body, registers, module []byte
}

func (work *jitBuffers) cacheableBlock(mod []byte, directRegs bool) ([]byte, []jitBinding) {
	if !bytes.HasPrefix(mod, regionPrefix) || !bytes.Contains(mod, opLoad) {
		return mod, nil
	}
	code, tail, err := readField(mod[len(regionPrefix):])
	if err != nil || len(tail) != 0 || len(code) == 0 || code[0] != 1 {
		return mod, nil
	}
	b, tail, err := readField(code[1:])
	if err != nil || len(tail) != 0 {
		return mod, nil
	}
	r := wasmReader{b: b}
	address := 4 + r.locals() // Four parameters precede the function's locals.
	if r.err != nil || address >= 1<<32-1 || b[0] >= 127 {
		return mod, nil
	}
	var locals regionLocals
	bounded := false
	var bindings []jitBinding
	last := len(b) - len(r.b)
	out := slices.Grow(work.body[:0], len(b)+512)
	out = append(out, b[:last]...)
	out[0]++
	out = append(out, 1, 0x7e)
	for len(r.b) > 0 && r.err == nil {
		pos := len(b) - len(r.b)
		if directRegs && locals.depth == 1 && len(bindings) == 0 && bytes.HasPrefix(r.b, currentMember) {
			bounded = true
		}
		if bytes.HasPrefix(r.b, opLoad) {
			if binding, n := checkedEntry(r); n != 0 {
				if len(bindings) == 64 { // global indices must fit one ULEB byte
					return mod, nil
				}
				out = appendEntry(append(out, b[last:pos]...), byte(2*len(bindings)), address, bounded && binding.offset <= descriptorMask)
				bindings = append(bindings, binding)
				r.b = r.b[n:]
				last = pos + n
				continue
			}
		}
		op := r.byte()
		if directRegs {
			locals.record(op, r, len(out)+pos-last)
		}
		if op == 0x23 || op == 0x24 {
			return mod, nil
		}
		if op == 0x42 && len(bindings) > 0 {
			// The current descriptor address is also used by the hand-back path.
			i := len(bindings) - 1
			v, n := binary.Uvarint(r.b)
			if n > 0 && r.b[n-1]&0x40 == 0 && v == uint64(bindings[i].offset) {
				out = append(out, b[last:pos]...)
				out = append(out, 0x23, byte(2*i))
				last = pos + 1 + n
			}
		}
		r.skipImmediate(op)
	}
	if r.err != nil || len(bindings) == 0 {
		return mod, nil
	}
	out = append(out, b[last:]...)
	work.body = out
	var globals [][]byte
	exports := [][]byte{regionExport}
	for i := range bindings {
		globals = append(globals, []byte{126, 1, 66, 0, 11}, []byte{127, 1, 65, 0, 11})
		for _, n := range []int{2 * i, 2*i + 1} {
			exports = append(exports, exportName(strconv.Itoa(n), 3, byte(n)))
		}
	}
	if directRegs {
		out = locals.rewrite(out, work)
	}
	result := slices.Grow(work.module[:0], len(out)+len(regionHeader)+len(globals)*12+32)
	result = append(result, regionHeader...)
	result = append(result, sec(6, vector(globals...))...)
	result = append(result, sec(7, vector(exports...))...)
	size := leb(uint32(len(out)))
	result = append(result, 10)
	result = binary.AppendUvarint(result, uint64(1+len(size)+len(out)))
	result = append(result, 1)
	result = append(result, size...)
	work.module = append(result, out...)
	return work.module, bindings
}
