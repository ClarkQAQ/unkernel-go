package kernel

import (
	"bytes"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

func TestCompilerParallel(t *testing.T) {
	ctx := t.Context()
	rt := wazero.NewRuntime(ctx)
	defer rt.Close(ctx)
	parallel := experimental.WithCompilationWorkers(ctx, 4)
	const count = 1024
	functions := make([][]byte, count)
	for i := range functions {
		functions[i] = body(0x41, 0)
	}
	// Reordering compilation must not change a forward call's destination.
	functions[0] = body(append([]byte{0x10}, leb(count-1)...)...)
	functions[count-1] = body(append(bytes.Repeat([]byte{1}, 32768), 0x41, 42)...)
	binary := func() []byte {
		return module(sec(1, vector([]byte{0x60, 0, 1, 0x7f})),
			sec(3, append(leb(count), make([]byte, count)...)),
			sec(7, vector(exportName("run", 0, 0))), sec(10, vector(functions...)))
	}
	mod, err := rt.Instantiate(parallel, binary())
	if err != nil {
		t.Fatal(err)
	}
	if v, err := mod.ExportedFunction("run").Call(ctx); err != nil || len(v) != 1 || v[0] != 42 {
		t.Fatalf("run = %v, %v", v, err)
	}

	// A second invalid body in an earlier shard must be reported first.
	functions[700] = body(0x20, 1)
	functions[37] = body(0x42, 0)
	bad := binary()
	_, want := rt.CompileModule(ctx, bad)
	_, got := rt.CompileModule(parallel, bad)
	if want == nil || got == nil || got.Error() != want.Error() || !strings.Contains(got.Error(), "[37]") {
		t.Fatalf("validation errors differ, parallel %v, serial %v", got, want)
	}
}

// Exercise the same memory32 imports and wrapped i64 addresses as the guest JIT.
func TestCompilerMemory(t *testing.T) {
	load := func(offset uint32) []byte {
		return append([]byte{0x20, 0, 0xa7, 0x29, 3}, leb(offset)...)
	}
	pair := append(load(0), load(8)...)
	store := append(load(0), 0x1a, 0x41, 0, 0x42, 42, 0x37, 3, 0)
	grow := []byte{0x20, 0, 0xa7, 0x04, 0x40, 0x41, 1, 0x40, 0, 0x1a, 0x0b}
	// Load at wrap(x + ((x >> 32) & 31)). Only a dominating check of
	// at least 31 extra bytes proves the dynamic offset safe.
	indexed := []byte{0x20, 0, 0x20, 0, 0x42, 32, 0x88, 0x42, 31, 0x83, 0x7c, 0xa7, 0x29, 3, 0}
	guard := append(load(31), 0x1a)
	maybe := append([]byte{0x20, 0, 0xa7, 0x41, 1, 0x71, 4, 0x40}, guard...)
	maybe = append(maybe, 11)
	wasm := module(
		sec(1, vector([]byte{0x60, 1, 0x7e, 1, 0x7e})),
		sec(2, vector(importName("env", "memory", 2, 1, 1, 2))),
		sec(3, []byte{8, 0, 0, 0, 0, 0, 0, 0, 0}),
		sec(7, vector(exportName("pair", 0, 0), exportName("store", 0, 1),
			exportName("overflow", 0, 2), exportName("grow", 0, 3), exportName("integer", 0, 4),
			exportName("mask", 0, 5), exportName("branch", 0, 6), exportName("short", 0, 7))),
		sec(10, vector(
			body(append(pair, 0x85)...),
			body(append(store, load(8)...)...),
			body(load(math.MaxUint32)...),
			body(append(grow, load(65536)...)...),
			// wrap(extend_s(wrap(x))) + ((-1 + 4) << 33), zero extended.
			body(0x20, 0, 0xa7, 0xac, 0xa7, 0x41, 0x7f, 0x41, 4, 0x6a, 0x41, 33, 0x74, 0x6a, 0xad),
			body(append(guard, indexed...)...),
			body(append(maybe, indexed...)...),
			body(append(append(load(15), 0x1a), indexed...)...),
		)),
	)
	ctx := t.Context()
	start := func(config wazero.RuntimeConfig) api.Module {
		t.Helper()
		rt := wazero.NewRuntimeWithConfig(ctx, config)
		t.Cleanup(func() { rt.Close(ctx) })
		env := module(sec(5, []byte{1, 1, 1, 2}), sec(7, vector(exportName("memory", 2, 0))))
		if _, err := rt.InstantiateWithConfig(ctx, env, wazero.NewModuleConfig().WithName("env")); err != nil {
			t.Fatal(err)
		}
		m, err := rt.Instantiate(ctx, wasm)
		if err != nil {
			t.Fatal(err)
		}
		m.Memory().WriteUint64Le(65528, 0x80000000000000ff)
		return m
	}
	ref := start(wazero.NewRuntimeConfigInterpreter())
	got := start(wazero.NewRuntimeConfig())
	for _, tc := range []struct {
		name string
		addr uint64
		trap bool
	}{
		{"pair", 65520, false}, {"pair", 65521, true}, {"pair", 1<<32 + 65520, false},
		{"pair", math.MaxUint64, true}, {"overflow", 1, true},
		{"mask", 31<<32 + 65497, false}, {"mask", 32<<32 + 65498, true},
		{"branch", 31<<32 + 65528, true}, {"branch", 65528, false},
		{"short", 31<<32 + 65513, true}, {"short", 15<<32 + 65513, false},
		{"store", 65528, true}, {"pair", 0, false}, {"integer", 0xfffffffd, false},
		{"integer", 0x80000000, false}, {"grow", 0, true}, {"grow", 1, false},
		{"pair", 65521, false}, {"grow", 1, false},
	} {
		want, refErr := ref.ExportedFunction(tc.name).Call(ctx, tc.addr)
		value, err := got.ExportedFunction(tc.name).Call(ctx, tc.addr)
		if (refErr != nil) != tc.trap || (err != nil) != tc.trap ||
			tc.trap && !strings.Contains(err.Error(), "out of bounds memory access") ||
			!slices.Equal(value, want) {
			t.Fatalf("%s(%#x) = %v, %v, interpreter = %v, %v", tc.name, tc.addr, value, err, want, refErr)
		}
		if tc.name == "store" {
			if v, ok := got.Memory().ReadUint64Le(0); !ok || v != 42 {
				t.Fatal("trap moved ahead of a visible store")
			}
		}
	}
}

// kw_run dispatches on (i32.wrap_i64(word & 255) - 1). Every destination
// including the default must survive folding the subtraction into the table.
func TestCompilerByteSwitch(t *testing.T) {
	ctx := t.Context()
	rt := wazero.NewRuntime(ctx)
	defer rt.Close(ctx)
	for _, tc := range []struct {
		size uint32
		op   byte
		bias uint32
	}{
		{89, 0x6b, math.MaxUint32},
		{256, 0x6a, 1},
	} {
		ops := make([]byte, 0, tc.size*10)
		for i := uint32(0); i <= tc.size; i++ {
			ops = append(ops, 2, 0x40)
		}
		ops = append(ops, 0x20, 0, 0x42, 0xff, 1, 0x83, 0xa7, 0x41, 1, tc.op, 0x0e)
		ops = append(ops, leb(tc.size)...)
		for i := uint32(0); i <= tc.size; i++ {
			ops = append(ops, leb(i)...)
		}
		for i := uint32(0); i <= tc.size; i++ {
			// end, i32.const i (two-byte signed LEB), return
			ops = append(ops, 11, 0x41, byte(i)|0x80, byte(i>>7), 15)
		}
		wasm := module(
			sec(1, vector([]byte{96, 1, 126, 1, 127})),
			sec(3, vector([]byte{0})),
			sec(7, vector(regionExport)),
			sec(10, vector(body(ops...))),
		)
		m, err := rt.Instantiate(ctx, wasm)
		if err != nil {
			t.Fatal(err)
		}
		f := m.ExportedFunction("f")
		for i := uint32(0); i < 256; i++ {
			word := 0xdeadbeefffffff00 | uint64(i)
			got, err := f.Call(ctx, word)
			want := min(i+tc.bias, tc.size)
			if err != nil || api.DecodeU32(got[0]) != want {
				t.Fatalf("size %d, word %#x = %v, %v, want %d", tc.size, word, got, err, want)
			}
		}
	}
}

func TestCompilerBitFields(t *testing.T) {
	ctx := t.Context()
	rt := wazero.NewRuntime(ctx)
	defer rt.Close(ctx)
	ref := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
	defer ref.Close(ctx)
	for _, tc := range []struct {
		shift, amount byte
		mask          uint32
		add           bool
	}{
		{0x88, 5, 0x7f8, true},   // register offset
		{0x87, 8, 0x3fff0, true}, // signed shift with sign bits masked out
		{0x88, 13, 0xff, false},
		{0x87, 60, 0xff, false}, // sign bits are live
		{0x88, 5, 0x7f9, true},  // noncontiguous
		{0x76, 37, 0x7f8, true}, // i32 reduces the shift count modulo 32
		{0x75, 30, 0xff, false},
	} {
		i32 := tc.shift < 0x80
		constant, and, add := byte(0x42), byte(0x83), byte(0x7c)
		if i32 {
			constant, and, add = 0x41, 0x71, 0x6a
		}
		ops := []byte{0x20, 0}
		if i32 {
			ops = append(ops, 0xa7)
		}
		ops = append(ops, constant, tc.amount, tc.shift, constant)
		ops = append(ops, leb(tc.mask)...)
		ops = append(ops, and)
		if tc.add {
			ops = append(ops, 0x20, 1)
			if i32 {
				ops = append(ops, 0xa7)
			}
			ops = append(ops, add)
		}
		if i32 {
			ops = append(ops, 0xad)
		}
		wasm := module(sec(1, vector([]byte{96, 2, 126, 126, 1, 126})),
			sec(3, vector([]byte{0})), sec(7, vector(regionExport)), sec(10, vector(body(ops...))))
		fn := func(rt wazero.Runtime) api.Function {
			m, err := rt.Instantiate(ctx, wasm)
			if err != nil {
				t.Fatal(err)
			}
			return m.ExportedFunction("f")
		}
		actual, expected := fn(rt), fn(ref)
		for _, x := range []uint64{0, 1, 0x80000000, 0xfeedfacecafebeef, math.MaxUint64} {
			want, refErr := expected.Call(ctx, x, ^x)
			got, err := actual.Call(ctx, x, ^x)
			if err != nil || refErr != nil || !slices.Equal(got, want) {
				t.Fatalf("%+v(%#x) = %v, %v, want %v, %v", tc, x, got, err, want, refErr)
			}
		}
	}
}

// kwemu computes NZCV with Wasm integers. Check the compiler against
// the interpreter for carry, signed overflow, borrow, and near matches.
func TestCompilerFlags(t *testing.T) {
	flags := func(sub, shifted bool, signMask uint32) []byte {
		b := []byte{1, 1, 0x7e} // i64 result in local 2
		if shifted {
			for i := byte(0); i < 2; i++ {
				b = append(b, 0x20, i, 0x42, 32, 0x86, 0x21, i)
			}
		}
		b = append(b, 0x20, 0, 0x20, 1)
		if sub {
			b = append(b, 0x7d)
		} else {
			b = append(b, 0x7c)
		}
		b = append(b, 0x22, 2, 0x42, 32, 0x88, 0x42)
		b = append(b, leb(signMask)...)
		b = append(b, 0x83, 0x20, 2, 0x50, 0xad, 0x42, 30, 0x86, 0x84)
		// C = sub ? a >= b : r < a.
		if sub {
			b = append(b, 0x20, 0, 0x20, 1, 0x5a)
		} else {
			b = append(b, 0x20, 2, 0x20, 0, 0x54)
		}
		b = append(b, 0xad, 0x42, 29, 0x86, 0x84)
		// V = MSB(sub ? (a ^ b) & (a ^ r) : (a ^ r) & (b ^ r)).
		if sub {
			b = append(b, 0x20, 0, 0x20, 1, 0x85, 0x20, 0, 0x20, 2, 0x85)
		} else {
			b = append(b, 0x20, 0, 0x20, 2, 0x85, 0x20, 1, 0x20, 2, 0x85)
		}
		b = append(b, 0x83, 0x42, 63, 0x88, 0x42, 28, 0x86, 0x84, 11)
		return append(leb(uint32(len(b))), b...)
	}
	wasm := module(sec(1, vector([]byte{96, 2, 126, 126, 1, 126})), sec(3, []byte{5, 0, 0, 0, 0, 0}),
		sec(7, vector(exportName("add", 0, 0), exportName("sub", 0, 1), exportName("add32", 0, 2), exportName("sub32", 0, 3), exportName("mask", 0, 4))),
		sec(10, vector(flags(false, false, 1<<31), flags(true, false, 1<<31), flags(false, true, 1<<31), flags(true, true, 1<<31), flags(false, false, 3<<30))))
	ctx := t.Context()
	start := func(config wazero.RuntimeConfig) api.Module {
		t.Helper()
		rt := wazero.NewRuntimeWithConfig(ctx, config)
		t.Cleanup(func() { rt.Close(ctx) })
		m, err := rt.Instantiate(ctx, wasm)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	ref, compiled := start(wazero.NewRuntimeConfigInterpreter()), start(wazero.NewRuntimeConfig())
	values := []uint64{0, 1, 2, math.MaxInt32, 1 << 31, math.MaxUint32, 1 << 32, math.MaxInt64, 1 << 63, math.MaxUint64, 0xaa55aa55aa55aa55}
	for name := range compiled.ExportedFunctionDefinitions() {
		expected, actual := ref.ExportedFunction(name), compiled.ExportedFunction(name)
		check := func(a, b uint64) {
			t.Helper()
			want, e := expected.Call(ctx, a, b)
			got, err := actual.Call(ctx, a, b)
			if e != nil || err != nil || !slices.Equal(got, want) {
				t.Fatalf("%s(%#x,%#x) = %#x, %v, want %#x, %v", name, a, b, got, err, want, e)
			}
		}
		for _, a := range values {
			for _, b := range values {
				check(a, b)
			}
		}
		r := rand.New(rand.NewPCG(41, 43))
		for range 2000 {
			check(r.Uint64(), r.Uint64())
		}
	}
}
