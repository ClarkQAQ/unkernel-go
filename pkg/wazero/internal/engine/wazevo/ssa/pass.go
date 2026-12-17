package ssa

import (
	"fmt"
	"runtime"

	"github.com/tetratelabs/wazero/internal/engine/wazevo/wazevoapi"
)

// RunPasses implements Builder.RunPasses.
//
// The order here matters; some pass depends on the previous ones.
//
// Note that passes suffixed with "Opt" are the optimization passes, meaning that they edit the instructions and blocks
// while the other passes are not, like passEstimateBranchProbabilities does not edit them, but only calculates the additional information.
func (b *builder) RunPasses() {
	b.runPreBlockLayoutPasses()
	b.runBlockLayoutPass()
	b.runPostBlockLayoutPasses()
	b.runFinalizingPasses()
}

func (b *builder) runPreBlockLayoutPasses() {
	passSortSuccessors(b)
	passDeadBlockEliminationOpt(b)
	// The result of passCalculateImmediateDominators will be used by various passes below.
	passCalculateImmediateDominators(b)
	passRedundantPhiEliminationOpt(b)
	passNopInstElimination(b)
	passMemoryRanges(b)
	passIntegerValues(b)

	// TODO: implement either conversion of irreducible CFG into reducible one, or irreducible CFG detection where we panic.
	// 	WebAssembly program shouldn't result in irreducible CFG, but we should handle it properly in just in case.
	// 	See FixIrreducible pass in LLVM: https://llvm.org/doxygen/FixIrreducible_8cpp_source.html

	// TODO: implement more optimization passes like:
	// 	block coalescing.
	// 	Copy-propagation.
	// 	Constant folding.
	// 	Common subexpression elimination.
	// 	Arithmetic simplifications.
	// 	and more!

	// passDeadCodeEliminationOpt could be more accurate if we do this after other optimizations.
	passDeadCodeEliminationOpt(b)
	b.donePreBlockLayoutPasses = true
}

func (b *builder) runBlockLayoutPass() {
	if !b.donePreBlockLayoutPasses {
		panic("runBlockLayoutPass must be called after all pre passes are done")
	}
	passLayoutBlocks(b)
	b.doneBlockLayout = true
}

// runPostBlockLayoutPasses runs the post block layout passes. After this point, CFG is somewhat stable,
// but still can be modified before finalizing passes. At this point, critical edges are split by passLayoutBlocks.
func (b *builder) runPostBlockLayoutPasses() {
	if !b.doneBlockLayout {
		panic("runPostBlockLayoutPasses must be called after block layout pass is done")
	}
	// TODO: Do more. e.g. tail duplication, loop unrolling, etc.

	b.donePostBlockLayoutPasses = true
}

// runFinalizingPasses runs the finalizing passes. After this point, CFG should not be modified.
func (b *builder) runFinalizingPasses() {
	if !b.donePostBlockLayoutPasses {
		panic("runFinalizingPasses must be called after post block layout passes are done")
	}
	// Critical edges are split, so we fix the loop nesting forest.
	passBuildLoopNestingForest(b)
	passBuildDominatorTree(b)
	// Now that we know the final placement of the blocks, we can explicitly mark the fallthrough jumps.
	b.markFallthroughJumps()
}

// passDeadBlockEliminationOpt searches the unreachable blocks, and sets the basicBlock.invalid flag true if so.
func passDeadBlockEliminationOpt(b *builder) {
	entryBlk := b.entryBlk()
	b.blkStack = append(b.blkStack, entryBlk)
	for len(b.blkStack) > 0 {
		reachableBlk := b.blkStack[len(b.blkStack)-1]
		b.blkStack = b.blkStack[:len(b.blkStack)-1]
		reachableBlk.visited = 1

		if !reachableBlk.sealed && !reachableBlk.ReturnBlock() {
			panic(fmt.Sprintf("%s is not sealed", reachableBlk))
		}

		if wazevoapi.SSAValidationEnabled {
			reachableBlk.validate(b)
		}

		for _, succ := range reachableBlk.success {
			if succ.visited == 1 {
				continue
			}
			b.blkStack = append(b.blkStack, succ)
		}
	}

	for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
		if blk.visited != 1 {
			blk.invalid = true
		}
		blk.visited = 0
	}
}

// passRedundantPhiEliminationOpt eliminates the redundant PHIs (in our terminology, parameters of a block).
// This requires the reverse post-order traversal to be calculated before calling this function,
// hence passCalculateImmediateDominators must be called before this.
func passRedundantPhiEliminationOpt(b *builder) {
	redundantParams := b.redundantParams[:0] // reuse the slice from previous iterations.

	// TODO: this might be costly for large programs, but at least, as far as I did the experiment, it's almost the
	//  same as the single iteration version in terms of the overall compilation time. That *might be* mostly thanks to the fact
	//  that removing many PHIs results in the reduction of the total instructions, not because of this indefinite iteration is
	//  relatively small. For example, sqlite speedtest binary results in the large number of redundant PHIs,
	//  the maximum number of iteration was 22, which seems to be acceptable but not that small either since the
	//  complexity here is O(BlockNum * Iterations) at the worst case where BlockNum might be the order of thousands.
	//  -- Note --
	// 	Currently, each iteration can run in any order of blocks, but it empirically converges quickly in practice when
	// 	running on the reverse post-order. It might be possible to optimize this further by using the dominator tree.
	for {
		changed := false
		_ = b.blockIteratorReversePostOrderBegin() // skip entry block!
		// Below, we intentionally use the named iteration variable name, as this comes with inevitable nested for loops!
		for blk := b.blockIteratorReversePostOrderNext(); blk != nil; blk = b.blockIteratorReversePostOrderNext() {
			params := blk.params.View()
			paramNum := len(params)

			for paramIndex := 0; paramIndex < paramNum; paramIndex++ {
				phiValue := params[paramIndex]
				redundant := true

				nonSelfReferencingValue := ValueInvalid
				for predIndex := range blk.preds {
					br := blk.preds[predIndex].branch
					// Resolve the alias in the arguments so that we could use the previous iteration's result.
					b.resolveArgumentAlias(br)
					pred := br.vs.View()[paramIndex]
					if pred == phiValue {
						// This is self-referencing: PHI from the same PHI.
						continue
					}

					if !nonSelfReferencingValue.Valid() {
						nonSelfReferencingValue = pred
						continue
					}

					if nonSelfReferencingValue != pred {
						redundant = false
						break
					}
				}

				if !nonSelfReferencingValue.Valid() {
					// This shouldn't happen, and must be a bug in builder.go.
					panic("BUG: params added but only self-referencing")
				}

				if redundant {
					redundantParams = append(redundantParams, redundantParam{
						index: paramIndex, uniqueValue: nonSelfReferencingValue,
					})
				}
			}

			if len(redundantParams) == 0 {
				continue
			}
			changed = true

			// Remove the redundant PHIs from the argument list of branching instructions.
			for predIndex := range blk.preds {
				redundantParamsCur, predParamCur := 0, 0
				predBlk := blk.preds[predIndex]
				branchInst := predBlk.branch
				view := branchInst.vs.View()
				for argIndex, value := range view {
					if len(redundantParams) == redundantParamsCur ||
						redundantParams[redundantParamsCur].index != argIndex {
						view[predParamCur] = value
						predParamCur++
					} else {
						redundantParamsCur++
					}
				}
				branchInst.vs.Cut(predParamCur)
			}

			// Still need to have the definition of the value of the PHI (previously as the parameter).
			for i := range redundantParams {
				redundantValue := &redundantParams[i]
				phiValue := params[redundantValue.index]
				// Create an alias in this block from the only phi argument to the phi value.
				b.alias(phiValue, redundantValue.uniqueValue)
			}

			// Finally, Remove the param from the blk.
			paramsCur, redundantParamsCur := 0, 0
			for paramIndex := 0; paramIndex < paramNum; paramIndex++ {
				param := params[paramIndex]
				if len(redundantParams) == redundantParamsCur || redundantParams[redundantParamsCur].index != paramIndex {
					params[paramsCur] = param
					paramsCur++
				} else {
					redundantParamsCur++
				}
			}
			blk.params.Cut(paramsCur)

			// Clears the map for the next iteration.
			redundantParams = redundantParams[:0]
		}

		if !changed {
			break
		}
	}

	// Reuse the slice for the future passes.
	b.redundantParams = redundantParams
}

// passDeadCodeEliminationOpt traverses all the instructions, and calculates the reference count of each Value, and
// eliminates all the unnecessary instructions whose ref count is zero.
// The results are stored at builder.valueRefCounts. This also assigns a InstructionGroupID to each Instruction
// during the process. This is the last SSA-level optimization pass and after this,
// the SSA function is ready to be used by backends.
//
// TODO: the algorithm here might not be efficient. Get back to this later.
func passDeadCodeEliminationOpt(b *builder) {
	nvid := int(b.nextValueID)
	if nvid >= len(b.valuesInfo) {
		l := nvid - len(b.valuesInfo) + 1
		b.valuesInfo = append(b.valuesInfo, make([]ValueInfo, l)...)
		view := b.valuesInfo[len(b.valuesInfo)-l:]
		for i := range view {
			view[i].alias = ValueInvalid
		}
	}

	// First, we gather all the instructions with side effects.
	liveInstructions := b.instStack[:0]
	// During the process, we will assign InstructionGroupID to each instruction, which is not
	// relevant to dead code elimination, but we need in the backend.
	var gid InstructionGroupID
	for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			cur.gid = gid
			switch cur.sideEffect() {
			case sideEffectTraps:
				// The trappable should always be alive.
				liveInstructions = append(liveInstructions, cur)
			case sideEffectStrict:
				liveInstructions = append(liveInstructions, cur)
				// The strict side effect should create different instruction groups.
				gid++
			}
		}
	}

	// Find all the instructions referenced by live instructions transitively.
	for len(liveInstructions) > 0 {
		tail := len(liveInstructions) - 1
		live := liveInstructions[tail]
		liveInstructions = liveInstructions[:tail]
		if live.live {
			// If it's already marked alive, this is referenced multiple times,
			// so we can skip it.
			continue
		}
		live.live = true

		// Before we walk, we need to resolve the alias first.
		b.resolveArgumentAlias(live)

		v1, v2, v3, vs := live.Args()
		if v1.Valid() {
			producingInst := b.InstructionOfValue(v1)
			if producingInst != nil {
				liveInstructions = append(liveInstructions, producingInst)
			}
		}

		if v2.Valid() {
			producingInst := b.InstructionOfValue(v2)
			if producingInst != nil {
				liveInstructions = append(liveInstructions, producingInst)
			}
		}

		if v3.Valid() {
			producingInst := b.InstructionOfValue(v3)
			if producingInst != nil {
				liveInstructions = append(liveInstructions, producingInst)
			}
		}

		for _, v := range vs {
			producingInst := b.InstructionOfValue(v)
			if producingInst != nil {
				liveInstructions = append(liveInstructions, producingInst)
			}
		}
	}

	// Now that all the live instructions are flagged as live=true, we eliminate all dead instructions.
	for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			if !cur.live {
				// Remove the instruction from the list.
				if prev := cur.prev; prev != nil {
					prev.next = cur.next
				} else {
					blk.rootInstr = cur.next
				}
				if next := cur.next; next != nil {
					next.prev = cur.prev
				}
				continue
			}

			// If the value alive, we can be sure that arguments are used definitely.
			// Hence, we can increment the value reference counts.
			v1, v2, v3, vs := cur.Args()
			if v1.Valid() {
				b.incRefCount(v1.ID(), cur)
			}
			if v2.Valid() {
				b.incRefCount(v2.ID(), cur)
			}
			if v3.Valid() {
				b.incRefCount(v3.ID(), cur)
			}
			for _, v := range vs {
				b.incRefCount(v.ID(), cur)
			}
		}
	}

	b.instStack = liveInstructions // we reuse the stack for the next iteration.
}

func (b *builder) incRefCount(id ValueID, from *Instruction) {
	if wazevoapi.SSALoggingEnabled {
		fmt.Printf("v%d referenced from %v\n", id, from.Format(b))
	}
	info := &b.valuesInfo[id]
	info.RefCount++
}

// passNopInstElimination eliminates the instructions which is essentially a no-op.
func passNopInstElimination(b *builder) {
	for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			switch cur.Opcode() {
			// TODO: add more logics here.
			case OpcodeIshl, OpcodeSshr, OpcodeUshr:
				x, amount := cur.Arg2()
				definingInst := b.InstructionOfValue(amount)
				if definingInst == nil {
					// If there's no defining instruction, that means the amount is coming from the parameter.
					continue
				}
				if definingInst.Constant() {
					v := definingInst.ConstantVal()

					if x.Type().Bits() == 64 {
						v = v % 64
					} else {
						v = v % 32
					}
					if v == 0 {
						b.alias(cur.Return(), x)
					}
				}
			}
		}
	}
}

// passSortSuccessors sorts the successors of each block in the natural program order.
func passSortSuccessors(b *builder) {
	for i := 0; i < b.basicBlocksPool.Allocated(); i++ {
		blk := b.basicBlocksPool.View(i)
		sortBlocks(blk.success)
	}
}

// Locally fold the integer address expressions emitted by lowered memory64 modules.
func passIntegerValues(b *builder) {
	var exprs [256]*Instruction
	var owner [256]*basicBlock
	for blk := b.blockIteratorReversePostOrderBegin(); blk != nil; blk = b.blockIteratorReversePostOrderNext() {
		for i := blk.rootInstr; i != nil; i = i.next {
			switch i.opcode {
			case OpcodeIconst, OpcodeIreduce, OpcodeSExtend,
				OpcodeIadd, OpcodeIsub, OpcodeImul, OpcodeBand, OpcodeBor, OpcodeBxor, OpcodeIshl, OpcodeUshr, OpcodeSshr:
			default:
				continue
			}
			var x, y *Instruction
			if i.v.Valid() {
				i.v = b.resolveAlias(i.v)
				x = b.InstructionOfValue(i.v)
			}
			if i.v2.Valid() {
				i.v2 = b.resolveAlias(i.v2)
				y = b.InstructionOfValue(i.v2)
			}
			if runtime.GOARCH == "arm64" && i.opcode == OpcodeBor && b.foldFlags(i) {
				continue
			}
			if i.opcode == OpcodeIreduce && x != nil {
				if x.opcode == OpcodeUExtend || x.opcode == OpcodeSExtend {
					if from, to, _ := x.ExtendData(); from == 32 && to == 64 && x.v.Type() == TypeI32 {
						b.alias(i.rValue, x.v)
						continue
					}
				}
				if x.opcode == OpcodeIconst {
					i.v = ValueInvalid
					i.AsIconst32(uint32(x.u1))
				}
			}
			if y != nil && y.opcode == OpcodeIconst {
				if y.u1 == 0 && (i.opcode == OpcodeIadd || i.opcode == OpcodeIsub || i.opcode == OpcodeBor || i.opcode == OpcodeBxor) {
					b.alias(i.rValue, i.v)
					continue
				}
				if x != nil && x.opcode == OpcodeIconst {
					var n uint64
					switch i.opcode {
					case OpcodeIadd:
						n = x.u1 + y.u1
					case OpcodeIsub:
						n = x.u1 - y.u1
					case OpcodeImul:
						n = x.u1 * y.u1
					case OpcodeBand:
						n = x.u1 & y.u1
					case OpcodeBor:
						n = x.u1 | y.u1
					case OpcodeBxor:
						n = x.u1 ^ y.u1
					case OpcodeIshl:
						n = x.u1 << (y.u1 & uint64(i.typ.Bits()-1))
					case OpcodeUshr:
						n = x.u1 >> (y.u1 & uint64(i.typ.Bits()-1))
					default:
						continue
					}
					i.v, i.v2 = ValueInvalid, ValueInvalid
					if i.typ == TypeI64 {
						i.AsIconst64(n)
					} else {
						i.AsIconst32(uint32(n))
					}
				}
			}
			h := (uint64(i.v)*19 + uint64(i.v2)*3 + uint64(i.opcode)*37 + i.u1) & 255
			if p := exprs[h]; p != nil && p.opcode == i.opcode && p.typ == i.typ && p.v == i.v && p.v2 == i.v2 && p.u1 == i.u1 && b.isDominatedBy(blk, owner[h]) {
				b.alias(i.rValue, p.rValue)
			} else {
				exprs[h] = i
				owner[h] = blk
			}
		}
	}
}

// Match the memory32 guard len - u32(index) < end emitted by memOpSetup.
// Each entry proves a range at a particular SSA length. Always check the
// full key and dominance: a collision can only miss an optimization.
func passMemoryRanges(b *builder) {
	type proof struct {
		addr         *Instruction
		blk          *basicBlock
		base, length Value
		limit        uint64
	}
	var guards [256]proof
	for blk := b.blockIteratorReversePostOrderBegin(); blk != nil; blk = b.blockIteratorReversePostOrderNext() {
		for i := blk.rootInstr; i != nil; i = i.next {
			if i.opcode != OpcodeExitIfTrueWithCode || i.u1 != uint64(wazevoapi.ExitCodeMemoryOutOfBounds) || i.prev == nil || i.next == nil {
				continue
			}
			cmp := b.InstructionOfValue(i.v2)
			if cmp == nil || cmp.opcode != OpcodeIcmp || IntegerCmpCond(cmp.u1) != IntegerCmpCondSignedLessThan {
				continue
			}
			remaining := b.InstructionOfValue(cmp.v)
			if remaining == nil || remaining.opcode != OpcodeIsub || remaining.typ != TypeI64 {
				continue
			}
			limit := b.InstructionOfValue(cmp.v2)
			ext := b.InstructionOfValue(remaining.v2)
			if limit == nil || limit.opcode != OpcodeIconst || limit.u1 > 1<<33 || ext == nil || ext.opcode != OpcodeUExtend {
				continue
			}
			if from, to, _ := ext.ExtendData(); from != 32 || to != 64 {
				continue
			}
			length := b.resolveAlias(remaining.v)
			base := b.resolveAlias(ext.v)
			if z := b.InstructionOfValue(base); z != nil && z.opcode == OpcodeIreduce {
				base = b.resolveAlias(z.v)
			}
			lookup := func(x Value, end uint64) *proof {
				cur := &guards[x.ID()&255]
				if cur.blk != nil && cur.base == x && cur.length == length && cur.limit >= end && b.isDominatedBy(blk, cur.blk) {
					return cur
				}
				return nil
			}
			prev := lookup(base, limit.u1)
			delta := ValueInvalid
			if prev == nil {
				// If index = base + (value & mask), a proof covering end+mask
				// guarantees both the access and that the addition cannot wrap.
				if add := b.InstructionOfValue(base); add != nil && add.opcode == OpcodeIadd {
					rhs := b.InstructionOfValue(b.resolveAlias(add.v2))
					if rhs != nil && rhs.opcode == OpcodeBand {
						rhs = b.InstructionOfValue(b.resolveAlias(rhs.v2))
					}
					if rhs != nil && rhs.opcode == OpcodeIconst && rhs.u1 <= 1<<32-1 {
						prev = lookup(b.resolveAlias(add.v), limit.u1+rhs.u1)
						delta = add.v2
					}
				}
			}
			addr := guardedAddress(i, ext)
			if prev == nil {
				cur := &guards[base.ID()&255]
				if cur.blk == nil || cur.limit < limit.u1 {
					*cur = proof{addr, blk, base, length, limit.u1}
				}
				continue
			}
			// A checked range can outlive memory.grow, but a computed
			// host pointer is reusable only with the same memory base.
			if addr != nil && prev.addr != nil && b.resolveAlias(addr.v) == b.resolveAlias(prev.addr.v) {
				if !delta.Valid() {
					b.alias(addr.rValue, prev.addr.rValue)
				} else if delta.Type() == TypeI64 {
					addr.v, addr.v2 = prev.addr.rValue, delta
				}
			}
			i.prev.next = i.next
			i.next.prev = i.prev
		}
	}
}

// The address, when materialized immediately after a check, is
// memory_base + uextend(index). Only match the exact same extension.
func guardedAddress(i *Instruction, ext *Instruction) *Instruction {
	p := i.next
	if p == nil || p.opcode != OpcodeUExtend || p.v != ext.v || p.u1 != ext.u1 {
		return nil
	}
	n := p.next
	if n != nil && n.opcode == OpcodeIadd && n.v2 == p.rValue {
		return n
	}
	return nil
}

// Fold the exact bit patterns used for the N,Z,C,V flags of a 64-bit result.
func (b *builder) foldFlags(i *Instruction) bool {
	if i.typ != TypeI64 {
		return false
	}
	def := func(v Value, op Opcode) *Instruction {
		if !v.Valid() {
			return nil
		}
		p := b.InstructionOfValue(b.resolveAlias(v))
		if p == nil || p.opcode != op {
			return nil
		}
		return p
	}
	is := func(v Value, k uint64) bool {
		p := def(v, OpcodeIconst)
		return p != nil && p.u1 == k
	}
	eq := func(x, y Value) bool {
		if x.Type() != y.Type() {
			return false
		}
		if b.resolveAlias(x) == b.resolveAlias(y) {
			return true
		}
		if k := def(x, OpcodeIconst); k != nil {
			return is(y, k.u1)
		}
		return false
	}
	shifted := func(v Value, op Opcode, amount uint64) Value {
		p := def(v, op)
		if p == nil || !is(p.v2, amount) {
			return ValueInvalid
		}
		return p.v
	}
	flag := func(v Value) *Instruction {
		ext := def(v, OpcodeUExtend)
		if ext == nil {
			return nil
		}
		return def(ext.v, OpcodeIcmp)
	}
	if p := def(i.v, OpcodeBand); p != nil && is(p.v2, 0x80000000) {
		r := shifted(p.v, OpcodeUshr, 32)
		z := flag(shifted(i.v2, OpcodeIshl, 30))
		if r.Valid() && r.Type() == TypeI64 && z != nil && IntegerCmpCond(z.u1) == IntegerCmpCondEqual && eq(z.v, r) && is(z.v2, 0) {
			i.opcode, i.v, i.v2 = OpcodeNZ, r, r
			return true
		}
	}
	nzc := def(i.v, OpcodeBor)
	if nzc == nil {
		return false
	}
	nz := def(nzc.v, OpcodeNZ)
	if nz == nil {
		return false
	}
	c := flag(shifted(nzc.v2, OpcodeIshl, 29))
	mask := def(shifted(shifted(i.v2, OpcodeIshl, 28), OpcodeUshr, 63), OpcodeBand)
	if c == nil || mask == nil {
		return false
	}
	p, q := def(mask.v, OpcodeBxor), def(mask.v2, OpcodeBxor)
	if p == nil || q == nil {
		return false
	}
	r := nz.v
	calc := b.InstructionOfValue(b.resolveAlias(r))
	if calc == nil || calc.typ != TypeI64 {
		return false
	}
	x, y := calc.v, calc.v2
	switch IntegerCmpCond(c.u1) {
	case IntegerCmpCondUnsignedLessThan:
		// Add: C = r < x, V = msb((x ^ r) & (y ^ r)).
		if calc.opcode != OpcodeIadd || !eq(c.v, r) || !eq(c.v2, x) || !eq(p.v, x) || !eq(p.v2, r) || !eq(q.v, y) || !eq(q.v2, r) {
			return false
		}
		i.opcode = OpcodeNZCVAdd
	case IntegerCmpCondUnsignedGreaterThanOrEqual:
		// Subtract: C = x >= y, V = msb((x ^ y) & (x ^ r)).
		if calc.opcode == OpcodeIadd {
			k := def(y, OpcodeIconst)
			if k == nil || !is(c.v2, -k.u1) {
				return false
			}
			y = c.v2
		} else if calc.opcode != OpcodeIsub || !eq(c.v2, y) {
			return false
		}
		if !eq(c.v, x) || !eq(p.v, x) || !eq(p.v2, y) || !eq(q.v, x) || !eq(q.v2, r) {
			return false
		}
		i.opcode = OpcodeNZCVSub
	default:
		return false
	}
	i.v, i.v2 = x, y
	return true
}
