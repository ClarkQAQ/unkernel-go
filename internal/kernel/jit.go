package kernel

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

// Implemented by the local wazero fork. A downstream build using stock
// wazero can still install a block through the typed Wasm glue.
type tableBinder interface {
	BindTableFunction(api.Module, uint32, string, []api.ValueType, []api.ValueType) (func(), bool)
}

type jitHost struct {
	vm       *VM
	env      api.Module
	binder   wazero.CompiledModule
	swap     api.Function
	slots    map[uint32]jitSlot
	compiled uint64
	bytes    uint64
	elapsed  time.Duration

	knownEmitter bool
	table        tableBinder
	ready        chan *jitRequest
	pending      map[uint32]*jitRequest
	inflight     int
	fallbackLock sync.Mutex
	buffers      sync.Pool
}

type jitRequest struct {
	slot     uint32
	size     int
	code     wazero.CompiledModule
	bindings []jitBinding
	err      error
	elapsed  time.Duration
}

type jitSlot struct {
	block, ops api.Module
	previous   uint64
	restore    func()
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
	// Only this emitter guarantees that the register file cannot alias
	// guest memory, even when the module shape matches a custom kernel.
	const a64Kernel = "d22b3b9da315ac1ac3f4553eb3df3b9f3387d5ca4d62182189722f44e3f1085e"
	j.table, _ = env.(tableBinder)
	if !k.shared {
		var sum [sha256.Size]byte
		if m, ok := k.compiled.(interface{ SourceSHA256() [sha256.Size]byte }); ok {
			sum = m.SourceSHA256()
		} else {
			sum = sha256.Sum256(k.cfg.Wasm)
		}
		j.knownEmitter = fmt.Sprintf("%x", sum) == a64Kernel
	}

	j.vm, j.env, j.slots = k, env, map[uint32]jitSlot{}
	if !j.knownEmitter || j.table == nil {
		if err := j.initGlue(); err != nil {
			return err
		}
	}
	if workers := min(4, runtime.GOMAXPROCS(0)-1); !k.shared && workers > 0 {
		j.ready = make(chan *jitRequest, workers)
		j.pending = make(map[uint32]*jitRequest)
	}
	return nil
}

func (j *jitHost) initGlue() error {
	k := j.vm
	// Keep one Wasm stack per vCPU for table.get / table.set. The previous
	// funcref belongs to the kernel and stays live until its slot is restored.
	swap := module(
		sec(1, vector([]byte{96, 2, 127, 112, 1, 112})),
		sec(2, vector(importName("env", "table", 1, 112, 0, 0))),
		sec(3, vector([]byte{0})),
		sec(7, vector(exportName("swap", 0, 0))),
		sec(10, vector(body(32, 0, 37, 0, 32, 0, 32, 1, 38, 0))))
	table, e := k.rt.InstantiateWithConfig(experimental.WithImportResolver(k.ctx, func(name string) api.Module {
		if name == "env" {
			return j.env
		}
		return nil
	}), swap, wazero.NewModuleConfig().WithName(""))
	if e != nil {
		return e
	}
	// Resolve f through a typed import. Keeping this instance in the slot
	// also keeps the function reference live in both wazero engines.
	glue := module(
		sec(1, vector([]byte{96, 4, 126, 126, 126, 126, 1, 126})),
		sec(2, vector(importName("block", "f", 0, 0))),
		sec(6, vector([]byte{112, 0, 210, 0, 11})),
		sec(7, vector(exportName("ref", 3, 0))))
	binder, e := k.rt.CompileModule(k.ctx, glue)
	if e != nil {
		return e
	}
	j.swap = table.ExportedFunction("swap")
	j.binder = binder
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
	j.drain(ctx)
	b, ok := j.vm.mem.Read(uint32(a[0]), uint32(a[1]))
	if !ok {
		return neg(1)
	}
	work, _ := j.buffers.Get().(*jitBuffers)
	if work == nil {
		work = &jitBuffers{}
	}
	req := &jitRequest{slot: uint32(a[2]), size: len(b)}
	start := time.Now()
	if j.inflight < cap(j.ready) && len(a) >= 4 && a[3]&1 != 0 && bytes.HasPrefix(b, regionPrefix) {
		// kwemu's original stub hands control back to the interpreter at
		// instruction zero. Leave it installed until compilation finishes.
		if err := j.release(ctx, req.slot); err != nil {
			panic(err)
		}
		j.pending[req.slot] = req
		j.inflight++
		work.source = append(work.source[:0], b...)
		// The guest adapts its threshold to time blocked in this import.
		// Background CPU time overlaps the guest and must not be charged twice.
		req.elapsed = time.Since(start)
		j.vm.tasks.Go(func() {
			j.compile(j.vm.ctx, req, work, work.source)
			j.ready <- req
		})
	} else {
		delete(j.pending, req.slot)
		j.compile(ctx, req, work, b)
		req.elapsed = time.Since(start)
		if !j.link(ctx, req) {
			return neg(1)
		}
	}
	if j.compiled < 32 {
		return 0
	}
	if j.elapsed.Microseconds()*1024 > int64(j.bytes)*100 {
		return 2
	}
	return 1
}

func (j *jitHost) compile(ctx context.Context, req *jitRequest, work *jitBuffers, b []byte) {
	defer j.buffers.Put(work)
	if !j.vm.shared && (j.knownEmitter || j.vm.cache != nil) {
		b, req.bindings = work.cacheableBlock(b, j.knownEmitter)
	}
	if j.ready != nil && j.table == nil {
		// Upstream v1.12 can publish a cache hit before entry setup.
		j.fallbackLock.Lock()
		defer j.fallbackLock.Unlock()
	}
	req.code, req.err = j.vm.rt.CompileModule(ctx, b)
}

// Only the vCPU can change the Wasm function table. A free or replacement
// invalidates a pending request, even if its slot number is reused.
func (j *jitHost) drain(ctx context.Context) {
	for len(j.ready) > 0 {
		req := <-j.ready
		j.inflight--
		if j.pending[req.slot] != req {
			if req.err != nil && j.vm.ctx.Err() == nil {
				j.failed(req.err)
			}
			if req.code != nil {
				req.code.Close(ctx)
			}
			continue
		}
		delete(j.pending, req.slot)
		j.link(ctx, req)
	}
}

func (j *jitHost) failed(err error) {
	if j.vm.jitFailed.Add(1) == 1 {
		fmt.Fprintf(j.vm.cfg.Stderr, "[unkernel JIT] %v\n", err)
	}
}

func (j *jitHost) link(ctx context.Context, req *jitRequest) bool {
	err := req.err
	if err == nil {
		start := time.Now()
		err = j.install(ctx, req.code, req.bindings, req.slot)
		req.elapsed += time.Since(start)
	}
	if err != nil {
		j.failed(err)
		return false
	}
	j.vm.jitCompiled.Add(1)
	j.compiled++
	j.bytes += uint64(req.size)
	j.elapsed += req.elapsed
	return true
}

// JIT blocks import only the shared memory and table. Avoid a separate
// random number generator and module configuration for every instance.
var blockConfig = wazero.NewModuleConfig().WithName("").WithStartFunctions().WithRandSource(rand.Reader)

func (j *jitHost) install(ctx context.Context, code wazero.CompiledModule, bindings []jitBinding, slot uint32) (err error) {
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
	block, e := j.vm.rt.InstantiateModule(env, code, blockConfig)
	if e != nil {
		return e
	}
	defer func() {
		if err != nil {
			block.Close(ctx)
		}
	}()
	for i, binding := range bindings {
		binding.install(block, i)
	}
	if j.knownEmitter && j.table != nil {
		if e = j.release(ctx, slot); e != nil {
			return e
		}
		const i64 = api.ValueTypeI64
		if restore, ok := j.table.BindTableFunction(block, slot, "f", []api.ValueType{i64, i64, i64, i64}, []api.ValueType{i64}); ok {
			j.slots[slot] = jitSlot{block: block, code: code, restore: restore}
			return nil
		}
	}
	if j.binder == nil {
		if err = j.initGlue(); err != nil {
			return err
		}
	}
	bind := experimental.WithImportResolver(ctx, func(name string) api.Module {
		if name == "block" {
			return block
		}
		return nil
	})
	ops, e := j.vm.rt.InstantiateModule(bind, j.binder, blockConfig)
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
	stack := []uint64{uint64(slot), ops.ExportedGlobal("ref").Get()}
	if e = j.swap.CallWithStack(ctx, stack); e != nil {
		return e
	}
	j.slots[slot] = jitSlot{block: block, ops: ops, previous: stack[0], code: code}
	return nil
}

func (j *jitHost) release(ctx context.Context, slot uint32) error {
	delete(j.pending, slot)
	s, ok := j.slots[slot]
	if !ok {
		return nil
	}
	if s.restore != nil {
		s.restore()
	} else {
		if e := j.swap.CallWithStack(ctx, []uint64{uint64(slot), s.previous}); e != nil {
			return e
		}
		s.ops.Close(ctx)
	}
	delete(j.slots, slot)
	s.block.Close(ctx)
	return s.code.Close(ctx)
}

// shutdown runs after the vCPUs and all compilation jobs have finished.
// Restore scoped references before Runtime.Close drops the module instances.
func (j *jitHost) shutdown(ctx context.Context) {
	clear(j.pending)
	j.drain(ctx)
	for _, slot := range j.slots {
		if slot.restore != nil {
			slot.restore()
		}
	}
	clear(j.slots)
}

func (k *VM) JITStats() (compiled, failed uint64) { return k.jitCompiled.Load(), k.jitFailed.Load() }
