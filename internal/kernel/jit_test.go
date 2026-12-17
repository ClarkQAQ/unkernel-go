package kernel

import (
	"io"
	"math"
	"runtime"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// Provide a real Wasm table so a stale installation is observable through call_indirect.
func TestJITSlotReuse(t *testing.T) {
	for _, engine := range []struct {
		name string
		cfg  wazero.RuntimeConfig
	}{
		{"default", wazero.NewRuntimeConfig()},
		{"interpreter", wazero.NewRuntimeConfigInterpreter()},
	} {
		t.Run(engine.name, func(t *testing.T) {
			for _, path := range []string{"glue", "direct"} {
				t.Run(path, func(t *testing.T) {
					t.Run("cached", func(t *testing.T) { testJITSlots(t, engine.cfg, wazero.NewCompilationCache(), path == "direct") })
					t.Run("uncached", func(t *testing.T) { testJITSlots(t, engine.cfg, nil, path == "direct") })
				})
			}
		})
	}
}

func newTestJIT(t testing.TB, config wazero.RuntimeConfig, cache wazero.CompilationCache, direct bool) (*VM, api.Function) {
	t.Helper()
	ctx := t.Context()
	rt := wazero.NewRuntimeWithConfig(ctx, config.WithCompilationCache(cache))
	k := &VM{ctx: ctx, cfg: Config{Stderr: io.Discard}, engine: engine{rt: rt, cache: cache}}
	t.Cleanup(func() {
		k.tasks.Wait()
		k.engine.close(ctx)
	})
	env, err := rt.InstantiateWithConfig(ctx, memoryModule(1, false), wazero.NewModuleConfig().WithName("env"))
	if err != nil {
		t.Fatal(err)
	}
	k.mem = env.Memory()
	mod := module(
		sec(1, vector([]byte{96, 4, 126, 126, 126, 126, 1, 126}, []byte{96, 0, 1, 126})),
		sec(3, []byte{2, 0, 1}), sec(4, []byte{1, 112, 0, 1}),
		sec(7, vector(exportName("__indirect_function_table", 1, 0), exportName("call", 0, 1))),
		sec(9, []byte{1, 0, 65, 0, 11, 1, 0}),
		sec(10, vector(body(66, 127), body(66, 0, 66, 0, 66, 0, 66, 0, 65, 0, 17, 0, 0))),
	)
	kernel, err := rt.Instantiate(ctx, mod)
	if err != nil {
		t.Fatal(err)
	}
	j := &k.jit
	if err := j.init(k, kernel); err != nil {
		t.Fatal(err)
	}
	j.ready = make(chan *jitRequest, 2)
	j.pending = make(map[uint32]*jitRequest)
	if direct {
		j.knownEmitter, j.binder, j.swap = true, nil, nil
	}
	return k, kernel.ExportedFunction("call")
}

func testJITSlots(t *testing.T, config wazero.RuntimeConfig, cache wazero.CompilationCache, direct bool) {
	ctx := t.Context()
	k, call := newTestJIT(t, config, cache, direct)
	j := &k.jit
	check := func(want uint64) {
		t.Helper()
		got, err := call.Call(ctx)
		if err != nil || got[0] != want {
			t.Fatalf("table[0] = %v, %v, want %d", got, err, want)
		}
	}
	compile := func(offset uint32, flags uint64) {
		t.Helper()
		b := regionFixture(offset, 1000)
		k.mem.WriteUint32Le(offset+32, 1000)
		k.mem.Write(0, b)
		rc := j.call(ctx, "kw_host_jit_compile", []uint64{0, uint64(len(b)), 0, flags})
		clear(view(k.mem, 0, uint32(len(b)))) // kwemu reuses the buffer immediately.
		if rc != 0 {
			t.Fatalf("compile returned %d", rc)
		}
	}
	compile(256, 0)
	if (j.slots[0].restore != nil) != direct || (j.binder == nil) != direct {
		t.Fatalf("unexpected binding, direct=%t", direct)
	}
	runtime.GC()
	check(256)
	compile(512, 1)
	check(math.MaxUint64)
	first := <-j.ready
	if (len(first.bindings) > 0) != (direct || cache != nil) {
		t.Fatalf("unexpected bindings for direct=%t cached=%t", direct, cache != nil)
	}
	j.call(ctx, "kw_host_jit_free", []uint64{0})
	compile(1024, 1)
	second := <-j.ready
	j.ready <- second
	j.ready <- first
	k.wasi(ctx, "clock_time_get", []uint64{1, 0, 0})
	runtime.GC()
	check(1024)
	j.call(ctx, "kw_host_jit_free", []uint64{0})
	check(math.MaxUint64)
	compile(2048, 1)
	j.call(ctx, "kw_host_jit_free", []uint64{0})
	k.tasks.Wait()
	j.drain(ctx)
	check(math.MaxUint64)
	if n, failed := k.JITStats(); n != 2 || failed != 0 || j.inflight != 0 || len(j.pending)+len(j.slots) != 0 {
		t.Fatalf("compiled=%d failed=%d inflight=%d pending=%d slots=%d", n, failed, j.inflight, len(j.pending), len(j.slots))
	}
}

func TestJITTableFallback(t *testing.T) {
	k, _ := newTestJIT(t, wazero.NewRuntimeConfig(), nil, true)
	// A table.get makes this block ineligible for a scoped binding.
	mod := regionWithPrologue(256, 1000, []byte{0x41, 0, 0x25, 0, 0x1a})
	k.mem.Write(0, mod)
	if k.jit.call(t.Context(), "kw_host_jit_compile", []uint64{0, uint64(len(mod)), 0, 0}) != 0 || k.jit.slots[0].ops == nil {
		t.Fatal("expected the typed Wasm fallback")
	}
	if err := k.jit.release(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkJITSlot(b *testing.B) {
	for _, path := range []string{"glue", "direct"} {
		b.Run(path, func(b *testing.B) {
			ctx := b.Context()
			k, _ := newTestJIT(b, wazero.NewRuntimeConfig(), nil, path == "direct")
			mod := regionFixture(256, 1000)
			// Keep the compiled code resident to isolate the link and release cost.
			code, err := k.rt.CompileModule(ctx, mod)
			if err != nil {
				b.Fatal(err)
			}
			defer code.Close(ctx)
			b.ReportAllocs()
			for b.Loop() {
				instance, err := k.rt.CompileModule(ctx, mod)
				if err != nil {
					b.Fatal(err)
				}
				if err = k.jit.install(ctx, instance, nil, 0); err != nil {
					b.Fatal(err)
				}
				if err = k.jit.release(ctx, 0); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestJITShutdown(t *testing.T) {
	k, call := newTestJIT(t, wazero.NewRuntimeConfig(), wazero.NewCompilationCache(), true)
	ctx := t.Context()
	mod := regionFixture(256, 1000)
	k.mem.Write(0, mod)
	k.jit.call(ctx, "kw_host_jit_compile", []uint64{0, uint64(len(mod)), 0, 0})
	if k.jit.slots[0].restore == nil {
		t.Fatal("missing scoped slot")
	}
	k.jit.shutdown(ctx)
	runtime.GC()
	if values, err := call.Call(ctx); err != nil || values[0] != math.MaxUint64 || len(k.jit.slots) != 0 {
		t.Fatalf("shutdown returned %v, %v", values, err)
	}
}
