package kernel

import (
	"bytes"
	"math"
	"slices"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

func cacheableBlock(mod []byte, direct bool) ([]byte, []jitBinding) {
	return new(jitBuffers).cacheableBlock(mod, direct)
}

func regionFixture(offset, op uint32) []byte {
	return regionWithPrologue(offset, op, nil)
}

func regionWithPrologue(offset, op uint32, prologue []byte) []byte {
	// Return (tgen ^ offset) + (actual op != expected op).
	ops := append(bytes.Clone(prologue), opLoad...)
	ops = append(ops, leb(offset+32)...)
	ops = append(ops, 0x41)
	ops = append(ops, leb(op)...)
	ops = append(ops, 0x47, 0x20, 1, 0xa7, 0x29, 3)
	ops = append(ops, leb(offset+8)...)
	ops = append(ops, 0x42)
	ops = append(ops, leb(offset)...)
	ops = append(ops, 0x85, 0x21, 2, 0xad, 0x20, 2, 0x7c)
	return append(bytes.Clone(regionHeader), append(sec(7, vector(regionExport)), sec(10, vector(body(ops...)))...)...)
}

func TestJITCacheBindings(t *testing.T) {
	t.Run("unchecked", func(t *testing.T) {
		checkJITBindings(t, nil, 1, 256, 16384)
	})
	// The loop's current-member read precedes the checked entry. It bounds
	// additions up through descriptorMask but cannot cover arbitrary offsets.
	preflight := append([]byte{2, 0x40}, currentMember...)
	preflight = append(preflight, 0x1a, 11)
	t.Run("bounded", func(t *testing.T) {
		checkJITBindings(t, preflight, 160, 256, descriptorMask)
	})
	t.Run("large", func(t *testing.T) {
		checkJITBindings(t, preflight, 160, descriptorMask+1, 160*65536-36)
	})
}

func checkJITBindings(t *testing.T, prologue []byte, pages, first, second uint32) {
	ctx := t.Context()
	rt := wazero.NewRuntime(ctx)
	defer rt.Close(ctx)
	env := module(sec(4, vector([]byte{112, 0, 0})), sec(5, append([]byte{1, 0}, leb(pages)...)),
		sec(7, vector(exportName("memory", 2, 0), exportName("table", 1, 0))))
	mem, err := rt.InstantiateWithConfig(ctx, env, wazero.NewModuleConfig().WithName("env"))
	if err != nil {
		t.Fatal(err)
	}
	var template []byte
	var compiled wazero.CompiledModule
	var pairs [][2]api.Module
	for _, binding := range []jitBinding{{first, 1000}, {second, 50000}} {
		raw := regionWithPrologue(binding.offset, binding.op, prologue)
		rewritten, bindings := cacheableBlock(raw, true)
		if !slices.Equal(bindings, []jitBinding{binding}) {
			t.Fatalf("bindings %v", bindings)
		}
		if compiled == nil {
			template = rewritten
			compiled, err = rt.CompileModule(ctx, template)
			if err != nil {
				t.Fatal(err)
			}
		} else if !bytes.Equal(template, rewritten) {
			t.Fatal("same region did not share its compiled code")
		}
		ref, err := rt.Instantiate(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		instance, err := rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig())
		if err != nil {
			t.Fatal(err)
		}
		bindings[0].install(instance, 0)
		mem.Memory().WriteUint32Le(binding.offset+32, binding.op)
		mem.Memory().WriteUint64Le(binding.offset+8, 1234)
		pairs = append(pairs, [2]api.Module{ref, instance})
	}
	for _, p := range pairs {
		limit := uint64(pages)*65536 - uint64(first) - 36
		if prologue != nil {
			limit = uint64(pages)*65536 - 0x8dd140 - 8
		}
		for _, cpu := range []uint64{0, 1, 1 << 32, math.MaxUint32, limit, limit + 1, 0} {
			want, refErr := p[0].ExportedFunction("f").Call(ctx, 0, cpu, 0, 0)
			got, err := p[1].ExportedFunction("f").Call(ctx, 0, cpu, 0, 0)
			if (refErr == nil) != (err == nil) || !slices.Equal(want, got) {
				t.Fatalf("cpu=%#x original %v, %v, cached %v, %v", cpu, want, refErr, got, err)
			}
		}
	}
}

func TestJITCacheFallback(t *testing.T) {
	raw := regionFixture(256, 1000)
	for i := range raw {
		got, bindings := cacheableBlock(raw[:i], true)
		if !bytes.Equal(got, raw[:i]) || len(bindings) != 0 {
			t.Fatalf("modified truncated module at byte %d", i)
		}
	}
	// A look-alike byte sequence inside a v128.const is data.
	imm := append(bytes.Clone(opLoad), 32, 0x41, 1, 0x47, 0x20, 1, 0xa7, 0x29, 3, 8, 0)
	ops := append([]byte{0xfd, 12}, imm...)
	ops = append(ops, 0x1a, 0x42, 0)
	mod := append(bytes.Clone(regionHeader), append(sec(7, vector(regionExport)), sec(10, vector(body(ops...)))...)...)
	if got, bindings := cacheableBlock(mod, true); !bytes.Equal(got, mod) || len(bindings) != 0 {
		t.Fatal("mistook vector constant for instructions")
	}
}

func TestJITRegisterLifetime(t *testing.T) {
	ctx := t.Context()
	rt := wazero.NewRuntime(ctx)
	defer rt.Close(ctx)
	env := module(sec(4, vector([]byte{112, 0, 0})), sec(5, []byte{1, 0, 1}),
		sec(7, vector(exportName("memory", 2, 0), exportName("table", 1, 0))))
	if _, err := rt.InstantiateWithConfig(ctx, env, wazero.NewModuleConfig().WithName("env")); err != nil {
		t.Fatal(err)
	}
	for _, recursive := range []bool{false, true} {
		b := []byte{1, 65, 126}
		for i := byte(0); i < 14; i++ {
			b = append(b, 0x20, 0, 0x21, xBase+i)
		}
		// X14 keeps Wasm's zero initializer when cpu == 0.
		b = append(b, 0x20, 1, 0xa7, 4, 0x40, 0x20, 0, 0x21, xBase+14, 11)
		if recursive {
			b = append(b, 0x41, 0, 4, 0x40, 66, 0, 66, 0, 66, 0, 66, 0, 0x10, 0, 0x1a, 11)
		}
		b = append(b, opLoad...)
		b = append(b, 32, 0x41, 1, 0x47, 0x20, 1, 0xa7, 0x29, 3, 8, 0x1a, 0x1a)
		b = append(b, 0x20, xBase, 0x20, xBase+14, 0x7c, 0x22, xBase+15, 11)
		mod := append(bytes.Clone(regionHeader), sec(7, vector(regionExport))...)
		mod = append(mod, sec(10, vector(append(leb(uint32(len(b))), b...)))...)
		got, bindings := cacheableBlock(mod, true)
		if len(bindings) != 1 {
			t.Fatal("missing binding")
		}
		r := wasmReader{b: got[len(regionHeader):]}
		if r.byte() != 6 {
			t.Fatal("missing global section")
		}
		r.uint()
		if n := r.uint(); n != 2 {
			t.Fatalf("recursive=%t globals=%d", recursive, n)
		}
		m, err := rt.Instantiate(ctx, got)
		if err != nil {
			t.Fatal(err)
		}
		bindings[0].install(m, 0)
		f := m.ExportedFunction("f")
		for _, tc := range []struct{ x, cpu, want uint64 }{{2, 1, 4}, {9, 65535, 0}, {3, 0, 3}, {11, 1, 22}} {
			v, err := f.Call(ctx, tc.x, tc.cpu, 0, 0)
			if tc.cpu == 65535 {
				if err == nil {
					t.Fatal("expected out-of-bounds load")
				}
			} else if err != nil || v[0] != tc.want {
				t.Fatalf("f(%d,%d) = %v, %v, want %d", tc.x, tc.cpu, v, err, tc.want)
			}
		}
	}
}

func TestJITRegisterFile(t *testing.T) {
	ctx := t.Context()
	rt := wazero.NewRuntime(ctx)
	defer rt.Close(ctx)
	env := module(sec(4, vector([]byte{112, 0, 0})), sec(5, []byte{1, 0, 1}),
		sec(7, vector(exportName("memory", 2, 0), exportName("table", 1, 0))))
	mem, err := rt.InstantiateWithConfig(ctx, env, wazero.NewModuleConfig().WithName("env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, recursive := range []bool{false, true} {
		b := append([]byte{1, 65, 126}, warmEntry...)
		for i := byte(0); i < 32; i++ {
			b = append(b, 0x20, 0, 0xa7, 0x29, 3)
			b = append(b, leb(uint32(i)*8)...)
			b = append(b, 0x21, xBase+i)
		}
		if recursive {
			b = append(b, 0x41, 0, 4, 0x40, 66, 0, 66, 0, 66, 0, 66, 0, 0x10, 0, 0x1a, 11)
		}
		b = append(b, opLoad...)
		b = append(b, 32, 0x41, 1, 0x47, 0x20, 1, 0xa7, 0x29, 3, 8, 0x1a, 0x1a)
		// Conditionally update each register except the read-only SP.
		b = append(b, 0x20, 2, 0xa7, 4, 0x40)
		for i := byte(0); i < 31; i++ {
			b = append(b, 0x20, xBase+i, 0x20, xBase+31, 0x7c, 0x21, xBase+i)
		}
		// The tee leaves one operand on the stack and updates the local.
		// Skip both writes on the other edge, then read X0 after the join.
		b = append(b, 0x20, xBase+2, 0x22, xBase, 0x20, xBase, 0x7c, 0x21, xBase+1)
		b = append(b, 11)
		b = append(b, 0x20, xBase, 0x20, xBase, 0x7c, 0x21, xBase+3)
		for i := byte(0); i < 31; i++ {
			b = append(b, 0x20, 0, 0xa7, 0x20, xBase+i, 0x37, 3)
			b = append(b, leb(uint32(i)*8)...)
		}
		b = append(b, savePC...)
		b = append(b, 0x42, 1, 11)
		mod := append(bytes.Clone(regionHeader), sec(7, vector(regionExport))...)
		mod = append(mod, sec(10, vector(append(leb(uint32(len(b))), b...)))...)
		template, bindings := cacheableBlock(mod, true)
		compat, _ := cacheableBlock(mod, false)
		if len(bindings) != 1 || bytes.Equal(template, compat) != recursive {
			t.Fatalf("unexpected register mapping for recursive=%t", recursive)
		}
		ref, err := rt.Instantiate(ctx, mod)
		if err != nil {
			t.Fatal(err)
		}
		got, err := rt.Instantiate(ctx, template)
		if err != nil {
			t.Fatal(err)
		}
		bindings[0].install(got, 0)
		for _, tc := range []struct{ x, cpu, update uint64 }{{0, 0, 1}, {1024, 16, 0}, {1031, 16, 1}, {1<<32 + 2048, 16, 1}, {65536 - 256, 16, 1}, {65536 - 255, 16, 1}, {math.MaxUint32, 16, 0}, {256, 16, 1}} {
			run := func(m api.Module) ([]uint64, bool, []byte) {
				all, _ := mem.Memory().Read(0, 65536)
				for i := range all {
					all[i] = byte(i)
				}
				res, err := m.ExportedFunction("f").Call(ctx, tc.x, tc.cpu, tc.update, 0)
				return res, err != nil, bytes.Clone(all)
			}
			want, trap, before := run(ref)
			actual, failed, after := run(got)
			if !slices.Equal(actual, want) || trap != failed || !bytes.Equal(before, after) {
				t.Fatalf("register file %+v recursive=%t: result=%v trap=%t, want %v trap=%t, same memory=%t", tc, recursive, actual, failed, want, trap, bytes.Equal(before, after))
			}
		}
	}
}
