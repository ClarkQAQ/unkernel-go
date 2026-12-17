package kernel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"unkernel/storage/snapshot"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"

	"github.com/tetratelabs/wazero/sys"
)

// Device receives upstream unkernel imports with the original parameter widths.
type Device interface {
	Call(context.Context, string, api.Memory, []uint64) (uint64, bool)
}

type Config struct {
	Restore         *snapshot.Image
	Wasm, Initrd    []byte
	Cmdline         string
	MemoryMiB, CPUs int
	CacheDir        string
	Stdout, Stderr  io.Writer
	Devices         []Device
	DisableJIT      bool
}
type VM struct {
	snap   snapshotSlot
	cfg    Config
	ctx    context.Context
	cancel context.CancelFunc
	engine
	mod                    api.Module
	cores                  []*cpuState
	consoleMu              sync.Mutex
	mem                    api.Memory
	start                  time.Time
	irqAddr                uint32
	pending                atomic.Uint32
	consoleSize            atomic.Uint32
	wake                   chan struct{}
	inputMu                sync.Mutex
	input                  bytes.Buffer
	bootFiles              map[uint32]int
	argv                   [][]byte
	mu                     sync.Mutex
	tasks                  sync.WaitGroup
	done                   chan struct{}
	finishOnce             sync.Once
	code                   int
	err                    error
	jit                    jitHost
	jitCompiled, jitFailed atomic.Uint64
}

func Start(ctx context.Context, cfg Config) (v *VM, err error) {
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.CPUs == 0 {
		cfg.CPUs = 1
	}
	if cfg.CPUs < 1 || cfg.CPUs > 16 {
		return nil, fmt.Errorf("unsupported vCPU count %d", cfg.CPUs)
	}
	if cfg.MemoryMiB == 0 {
		cfg.MemoryMiB = 256
	}
	if cfg.MemoryMiB < 1 || cfg.MemoryMiB >= 4096 {
		return nil, fmt.Errorf("memory MiB must be between 1 and 4095")
	}
	if cfg.Initrd == nil {
		cfg.Initrd, err = Section(cfg.Wasm, "unkernel.initrd")
		if err != nil {
			return nil, err
		}
	}
	if cfg.Cmdline == "" {
		var b []byte
		b, err = Section(cfg.Wasm, "unkernel.cmdline")
		if err != nil {
			return nil, err
		}
		cfg.Cmdline = string(b)
	}
	if cfg.Stdout == nil {
		cfg.Stdout = io.Discard
	}
	if cfg.Stderr == nil {
		cfg.Stderr = cfg.Stdout
	}
	c, cancel := context.WithCancel(ctx)
	k := &VM{ctx: c, cancel: cancel, cfg: cfg, start: time.Now(), wake: make(chan struct{}, 1), done: make(chan struct{}), bootFiles: map[uint32]int{}}
	defer func() {
		if err != nil {
			cancel()
			k.engine.close(context.Background())
		}
	}()
	k.argv = [][]byte{[]byte("vmlinux\x00")}
	if cfg.Cmdline != "" {
		k.argv = append(k.argv, append([]byte(cfg.Cmdline), 0))
	}
	k.engine, err = compileKernel(c, cfg.Wasm, cfg.CPUs, cfg.CacheDir)
	if err != nil {
		return nil, err
	}
	kernel := k.compiled
	pages := uint32(cfg.MemoryMiB) * 16
	env, err := k.rt.InstantiateWithConfig(c, memoryModule(pages, k.shared), wazero.NewModuleConfig().WithName("env"))
	if err != nil {
		return nil, fmt.Errorf("guest memory: %w", err)
	}
	k.mem = env.Memory()
	groups := map[string]wazero.HostModuleBuilder{}
	for _, def := range kernel.ImportedFunctions() {
		group, name, _ := def.Import()
		builder := groups[group]
		if builder == nil {
			builder = k.rt.NewHostModuleBuilder(group)
			groups[group] = builder
		}
		params := def.ParamTypes()
		var narrow []int
		for i, t := range params {
			if t == api.ValueTypeI32 || t == api.ValueTypeF32 {
				narrow = append(narrow, i)
			}
		}
		arity := len(params)
		results := len(def.ResultTypes())
		builder.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(call context.Context, m api.Module, s []uint64) {
			// The wazero stack stores one uint64 per slot. Wasm i32 inputs only define the low half.
			for _, i := range narrow {
				s[i] = uint64(uint32(s[i]))
			}
			var v uint64
			if group == "wasi_snapshot_preview1" {
				v = k.wasi(call, name, s[:arity])
			} else {
				v = k.host(call, name, s[:arity])
			}
			if results > 0 {
				s[0] = v
			}
		}), def.ParamTypes(), def.ResultTypes()).Export(name)
	}
	for _, builder := range groups {
		if _, err = builder.Instantiate(c); err != nil {
			return nil, err
		}
	}
	k.mod, err = k.rt.InstantiateModule(c, kernel, wazero.NewModuleConfig().WithName("kernel").WithStartFunctions())
	if err != nil {
		return nil, fmt.Errorf("instantiate kernel: %w", err)
	}
	g := k.mod.ExportedGlobal("wasm_host_irqs")
	if g == nil {
		return nil, errors.New("missing wasm_host_irqs")
	}
	k.irqAddr = uint32(g.Get())
	k.cores = make([]*cpuState, cfg.CPUs)
	k.cores[0] = &cpuState{module: k.mod, parked: map[uint64]chan uint64{}, jit: &k.jit}
	if end := k.mod.ExportedGlobal("_end"); end != nil && end.Get()+(32<<20)+uint64(len(cfg.Initrd)) > uint64(cfg.MemoryMiB)<<20 {
		return nil, errors.New("not enough guest memory for the kernel and initrd")
	}
	if !cfg.DisableJIT {
		if err = k.jit.init(k, k.mod); err != nil {
			return nil, err
		}
	}
	for _, d := range cfg.Devices {
		if binder, ok := d.(interface{ BindMemory(api.Memory) }); ok {
			binder.BindMemory(k.mem)
		}
		if irq, ok := d.(interface{ SetIRQ(func(uint32)) }); ok {
			irq.SetIRQ(k.IRQ)
		}
	}
	if cfg.Restore != nil {
		if err = k.loadSnapshot(cfg.Restore); err != nil {
			return nil, err
		}
		k.run("kw_resume")
	} else {
		k.run("_start")
	}
	go func() { <-c.Done(); k.finish(0, c.Err()) }()
	go func() {
		k.tasks.Wait()
		if c.Err() != nil {
			k.finish(0, c.Err())
		}
		for _, cpu := range k.cores {
			if cpu != nil {
				cpu.jit.shutdown(context.Background())
			}
		}
		k.engine.close(context.Background())
		close(k.done)
	}()
	return k, nil
}
func (k *VM) finish(code int, err error) {
	k.finishOnce.Do(func() { k.code, k.err = code, err; k.cancel() })
}
func (k *VM) run(name string, args ...uint64) {
	k.runOn(k.cores[0], name, args...)
}
func (k *VM) runOn(cpu *cpuState, name string, args ...uint64) {
	k.tasks.Add(1)
	var f api.Function
	if name == "ret_from_fork" {
		if reusable := cpu.forkCalls.Get(); reusable != nil {
			f = reusable.(api.Function)
		}
	}
	if f == nil {
		f = cpu.module.ExportedFunction(name)
	}
	callCtx := k.ctx
	if cpu.id != 0 {
		callCtx = context.WithValue(callCtx, cpuKey{}, cpu)
	}
	go func() {
		defer k.tasks.Done()
		if f == nil {
			k.finish(254, fmt.Errorf("missing kernel export %s", name))
			return
		}
		_, err := f.Call(callCtx, args...)
		if name == "ret_from_fork" {
			cpu.forkCalls.Put(f)
		}
		if err == stackDiscarded {
			return
		}
		if k.ctx.Err() != nil {
			return
		}
		if err == nil {
			err = fmt.Errorf("unexpected return from %s", name)
		}
		k.finish(254, err)
	}()
}

// A private exit token unwinds this task only. wazero returns it by identity.
var stackDiscarded = sys.NewExitError(0xfffffffc)

func (k *VM) switchTo(cpu *cpuState, a []uint64) uint64 {
	prev, next := a[0], a[1]
	var wait chan uint64
	k.mu.Lock()
	if a[3] == 0 {
		wait, cpu.resume = cpu.resume, nil
		if wait == nil {
			wait = make(chan uint64, 1)
		}
		cpu.parked[prev] = wait
	}
	old, ok := cpu.parked[next]
	delete(cpu.parked, next)
	if a[2] != 0 {
		if ok {
			close(old)
		}
		k.runOn(cpu, "ret_from_fork", prev, next)
	} else if ok {
		old <- prev
	} else {
		k.mu.Unlock()
		panic(fmt.Sprintf("unknown task %#x", next))
	}
	k.mu.Unlock()
	if a[3] != 0 {
		panic(stackDiscarded)
	}
	select {
	case id, ok := <-wait:
		if !ok {
			panic(stackDiscarded)
		}
		// Only the running task owns this vCPU. Reuse its drained channel
		// on the next switch, never one closed by wasm_stack_drop.
		cpu.resume = wait
		return id
	case <-k.ctx.Done():
		panic(stackDiscarded)
	}
}
func (k *VM) host(ctx context.Context, name string, a []uint64) uint64 {
	switch name {
	case "wasm_switch_to":
		return k.switchTo(k.currentCPU(ctx), a)
	case "wasm_driver_console_size":
		return uint64(k.consoleSize.Load())
	case "kw_host_jit_caps", "kw_host_jit_compile", "kw_host_jit_free":
		return k.currentCPU(ctx).jit.call(ctx, name, a)
	case "wasm_dump_stacktrace":
		b, ok := k.mem.Read(uint32(a[0]), uint32(a[1]))
		if ok && len(b) > 0 {
			n := runtime.Stack(b[:len(b)-1], false)
			b[n] = 0
		}
		return 0
	case "wasm_snapshot_point":
		return k.snapshotPoint(a)
	case "wasm_cpu_count":
		return uint64(k.cfg.CPUs)
	case "wasm_init_flag":
		return k.mod.ExportedGlobal("__wasm_init_memory_flag").Get()
	case "wasm_cpu_start":
		if e := k.startCPU(ctx, int(a[0]), a[1]); e != nil {
			panic(e)
		}
		return 0
	case "wasm_stack_drop":
		c := k.currentCPU(ctx)
		k.mu.Lock()
		if ch := c.parked[a[0]]; ch != nil {
			close(ch)
			delete(c.parked, a[0])
		}
		k.mu.Unlock()
		return 0
	}
	for _, dev := range k.cfg.Devices {
		if v, ok := dev.Call(ctx, name, k.mem, a); ok {
			return v
		}
	}
	if strings.HasPrefix(name, "wasm_driver_") {
		if strings.HasSuffix(name, "_init") || name == "wasm_driver_block_info" {
			return neg(19)
		}
		return neg(38)
	}
	panic(fmt.Sprintf("unimplemented kernel import %s", name))
}
func neg(n int64) uint64 { return uint64(-n) }
func (k *VM) IRQ(bit uint32) {
	if bit > 31 {
		return
	}
	k.pending.Or(1 << bit)
	select {
	case k.wake <- struct{}{}:
	default:
	}
}
func (k *VM) pollIRQ() {
	if k.pending.Load() == 0 {
		return
	}
	if n := k.pending.Swap(0); n != 0 {
		if k.shared {
			k.atomicIRQ(n)
		} else {
			current, _ := k.mem.ReadUint32Le(k.irqAddr)
			k.mem.WriteUint32Le(k.irqAddr, current|n)
		}
	}
}
func (k *VM) Write(p []byte) (int, error) {
	if k.ctx.Err() != nil {
		return 0, io.ErrClosedPipe
	}
	k.inputMu.Lock()
	n, _ := k.input.Write(p)
	k.inputMu.Unlock()
	k.IRQ(1)
	return n, nil
}
func (k *VM) Resize(cols, rows uint16) {
	k.consoleSize.Store(uint32(rows)<<16 | uint32(cols))
	k.IRQ(1)
}
func (k *VM) Wait() (int, error) { <-k.done; return k.code, k.err }
func (k *VM) Close() error       { k.finish(0, nil); <-k.done; return nil }
