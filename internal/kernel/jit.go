package kernel

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

type jitHost struct {
	vm       *VM
	kernel   api.Module
	env      api.Module
	binder   wazero.CompiledModule
	slots    map[uint32]jitSlot
	compiled atomic.Uint64
	bytes    uint64
	elapsed  time.Duration
}
type jitSlot struct {
	block, ops api.Module
	code       wazero.CompiledModule
}

func importName(mod, name string, rest ...byte) []byte {
	return append(append(str(mod), str(name)...), rest...)
}
func exportName(name string, kind, index byte) []byte { return append(str(name), kind, index) }
func vector(parts ...[]byte) []byte {
	b := leb(uint32(len(parts)))
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}
func body(ops ...byte) []byte {
	b := append([]byte{0}, ops...)
	b = append(b, 11)
	return append(leb(uint32(len(b))), b...)
}

func (j *jitHost) init(k *VM, kernel api.Module) error {
	// Generated glue shares the kernel's table across independently compiled guest code blocks.
	mt := []byte{2, 0, 0}
	if k.shared {
		mt = append([]byte{2, 3, 0}, leb(65536)...)
	}
	envBytes := module(sec(2, vector(importName("env", "memory", mt...), importName("kernel", "__indirect_function_table", 1, 112, 0, 0))), sec(7, vector(exportName("memory", 2, 0), exportName("table", 1, 0))))
	env, e := k.rt.InstantiateWithConfig(experimental.WithImportResolver(k.ctx, func(n string) api.Module {
		if n == "kernel" {
			return kernel
		}
		return nil
	}), envBytes, wazero.NewModuleConfig().WithName(""))
	if e != nil {
		return fmt.Errorf("JIT shared state: %w", e)
	}
	// Each installation remembers the original slot in a funcref global until it is freed.
	glue := module(
		sec(1, vector([]byte{96, 4, 126, 126, 126, 126, 1, 126}, []byte{96, 1, 127, 0})),
		sec(2, vector(importName("kernel", "__indirect_function_table", 1, 112, 0, 0), importName("block", "f", 0, 0))),
		sec(3, vector([]byte{1}, []byte{1})), sec(6, vector([]byte{112, 1, 208, 112, 11})),
		sec(7, vector(exportName("install", 0, 1), exportName("restore", 0, 2))), sec(9, vector([]byte{3, 0, 1, 0})),
		sec(10, vector(body(32, 0, 37, 0, 36, 0, 32, 0, 210, 0, 38, 0), body(32, 0, 35, 0, 38, 0))))
	binder, e := k.rt.CompileModule(k.ctx, glue)
	if e != nil {
		return e
	}
	j.kernel = kernel
	j.vm, j.env, j.binder, j.slots = k, env, binder, map[uint32]jitSlot{}
	return nil
}
func (j *jitHost) call(ctx context.Context, name string, a []uint64) uint64 {
	if j.vm == nil {
		if name == "kw_host_jit_compile" {
			return neg(1)
		}
		return 0
	}
	switch name {
	case "kw_host_jit_caps":
		caps := uint64(1 | 2 | 16 | 32 | 128 | 512)
		if j.vm.shared {
			caps |= 8
		}
		return caps
	case "kw_host_jit_free":
		if err := j.release(ctx, uint32(a[0])); err != nil {
			panic(err)
		}
		return 0
	}
	start := time.Now()
	b, ok := j.vm.mem.Read(uint32(a[0]), uint32(a[1]))
	if !ok {
		return neg(1)
	}
	if e := j.install(ctx, b, uint32(a[2])); e != nil {
		if j.vm.jitFailed.Add(1) == 1 {
			fmt.Fprintf(j.vm.cfg.Stderr, "[unkernel JIT] %v\n", e)
		}
		return neg(1)
	}
	j.vm.jitCompiled.Add(1)
	n := j.compiled.Add(1)
	j.bytes += uint64(len(b))
	j.elapsed += time.Since(start)
	if n < 32 {
		return 0
	}
	if j.elapsed.Microseconds()*1024 > int64(j.bytes)*100 {
		return 2
	}
	return 1
}
func (j *jitHost) install(ctx context.Context, b []byte, slot uint32) (err error) {
	code, e := j.vm.rt.CompileModule(ctx, b)
	if e != nil {
		return e
	}
	defer func() {
		if err != nil {
			code.Close(ctx)
		}
	}()
	env := experimental.WithImportResolver(ctx, func(name string) api.Module {
		if name == "env" {
			return j.env
		}
		return nil
	})
	block, e := j.vm.rt.InstantiateModule(env, code, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if e != nil {
		return e
	}
	defer func() {
		if err != nil {
			block.Close(ctx)
		}
	}()
	bind := experimental.WithImportResolver(ctx, func(name string) api.Module {
		if name == "block" {
			return block
		}
		if name == "kernel" {
			return j.kernel
		}
		return nil
	})
	ops, e := j.vm.rt.InstantiateModule(bind, j.binder, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if e != nil {
		return e
	}
	defer func() {
		if err != nil {
			ops.Close(ctx)
		}
	}()
	if e = j.release(ctx, slot); e != nil {
		return e
	}
	if _, e = ops.ExportedFunction("install").Call(ctx, uint64(slot)); e != nil {
		return e
	}
	j.slots[slot] = jitSlot{block, ops, code}
	return nil
}
func (j *jitHost) release(ctx context.Context, slot uint32) error {
	s, ok := j.slots[slot]
	if !ok {
		return nil
	}
	if _, e := s.ops.ExportedFunction("restore").Call(ctx, uint64(slot)); e != nil {
		return e
	}
	delete(j.slots, slot)
	s.ops.Close(ctx)
	s.block.Close(ctx)
	return s.code.Close(ctx)
}
func (k *VM) JITStats() (compiled, failed uint64) { return k.jitCompiled.Load(), k.jitFailed.Load() }
