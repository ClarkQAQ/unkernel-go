package kernel

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

type cpuKey struct{}
type cpuState struct {
	forkCalls sync.Pool
	id        int
	module    api.Module
	resume    chan uint64
	parked    map[uint64]chan uint64
	jit       *jitHost
}

func (k *VM) currentCPU(ctx context.Context) *cpuState {
	if cpu, ok := ctx.Value(cpuKey{}).(*cpuState); ok {
		return cpu
	}
	return k.cores[0]
}
func (k *VM) atomicIRQ(mask uint32) {
	// SMP memories are fixed-size and the kernel exports an aligned 32-bit IRQ word.
	b, ok := k.mem.Read(k.irqAddr, 4)
	if !ok || k.irqAddr%4 != 0 {
		panic("invalid SMP IRQ address")
	}
	atomic.OrUint32((*uint32)(unsafe.Pointer(&b[0])), mask)
}
func (k *VM) startCPU(ctx context.Context, id int, idle uint64) error {
	if id < 1 || id >= len(k.cores) || k.cores[id] != nil {
		return fmt.Errorf("invalid secondary CPU %d", id)
	}
	addr := uint32(k.mod.ExportedGlobal("__wasm_init_memory_flag").Get())
	if n, _ := k.mem.ReadUint32Le(addr); n != 2 {
		return errors.New("secondary CPU started before shared data initialization")
	}
	mod, e := k.rt.InstantiateModule(ctx, k.compiled, wazero.NewModuleConfig().WithName(fmt.Sprintf("cpu%d", id)).WithStartFunctions())
	if e != nil {
		return e
	}
	cpu := &cpuState{id: id, module: mod, parked: map[uint64]chan uint64{}, jit: &jitHost{}}
	if !k.cfg.DisableJIT {
		if e = cpu.jit.init(k, mod); e != nil {
			return e
		}
	}
	k.cores[id] = cpu
	entry := "kw_secondary_entry"
	if k.cfg.Restore != nil {
		entry = "kw_secondary_resume"
	}
	k.runOn(cpu, entry, idle)
	return nil
}
