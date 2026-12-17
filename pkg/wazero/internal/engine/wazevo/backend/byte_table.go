package backend

import "github.com/tetratelabs/wazero/internal/engine/wazevo/ssa"

// MatchByteTable folds a dense switch of (x & 255) + bias into a table
// indexed by the low byte of x. Small switches keep their compact table.
func MatchByteTable(c Compiler, index ssa.Value, count int) (ssa.Value, uint32, bool) {
	if count < 40 || count > 257 {
		return 0, 0, false
	}
	def := c.ValueDefinition(index)
	bias := uint32(0)
	var add, reduce *ssa.Instruction
	if c.MatchInstr(def, ssa.OpcodeIadd) || c.MatchInstr(def, ssa.OpcodeIsub) {
		x, y := def.Instr.Arg2()
		off := c.ValueDefinition(y).Instr
		if off == nil || off.Opcode() != ssa.OpcodeIconst {
			return 0, 0, false
		}
		bias = uint32(off.ConstantVal())
		if def.Instr.Opcode() == ssa.OpcodeIsub {
			bias = 0 - bias
		}
		add = def.Instr
		def = c.ValueDefinition(x)
	}
	if c.MatchInstr(def, ssa.OpcodeIreduce) {
		reduce = def.Instr
		def = c.ValueDefinition(reduce.Arg())
	}
	if !c.MatchInstr(def, ssa.OpcodeBand) {
		return 0, 0, false
	}
	x, y := def.Instr.Arg2()
	mask := c.ValueDefinition(y).Instr
	if mask == nil || mask.Opcode() != ssa.OpcodeIconst || mask.ConstantVal() != 255 {
		return 0, 0, false
	}
	if add != nil {
		add.MarkLowered()
	}
	if reduce != nil {
		reduce.MarkLowered()
	}
	def.Instr.MarkLowered()
	return x, bias, true
}

// PadByteTable includes the default target for out-of-range values.
// The optional bias wraps at 32 bits as in the original Wasm expression.
func PadByteTable(orig []uint32, bias uint32) []uint32 {
	var padded [256]uint32
	last := uint32(len(orig) - 1)
	for n := range padded {
		padded[n] = orig[min(uint32(n)+bias, last)]
	}
	return append(orig[:0], padded[:]...)
}
