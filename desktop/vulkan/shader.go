package vulkan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/tetratelabs/wazero"
)

type reflected struct {
	WGSL, EntryPoint, Error string
	Bindings                []binding
	DispatchScale           [3]uint32
	PushConstantSize        int
}
type binding struct {
	Set, Binding, Group, WGSLBinding, ArrayIndex uint32
	Kind                                         string
}

type translator struct {
	wasm     []byte
	rt       wazero.Runtime
	compiled wazero.CompiledModule
}

func (t *translator) close(ctx context.Context) {
	if t.rt != nil {
		t.rt.Close(ctx)
	}
}
func (t *translator) translate(ctx context.Context, spv []byte, opts string) (reflected, error) {
	var out reflected
	if t.compiled == nil {
		if t.rt == nil {
			t.rt = wazero.NewRuntime(ctx)
		}
		compiled, err := t.rt.CompileModule(ctx, t.wasm)
		if err != nil {
			return out, err
		}
		t.compiled = compiled
	}
	m, e := t.rt.InstantiateModule(ctx, t.compiled, wazero.NewModuleConfig().WithName(""))
	if e != nil {
		return out, e
	}
	defer m.Close(ctx)
	put := func(b []byte) (uint64, error) {
		v, e := m.ExportedFunction("kwvk_alloc").Call(ctx, uint64(len(b)))
		if e != nil {
			return 0, e
		}
		if !m.Memory().Write(uint32(v[0]), b) {
			return 0, errors.New("shader input exceeds translator memory")
		}
		return v[0], nil
	}
	p, e := put(spv)
	if e != nil {
		return out, e
	}
	o, e := put([]byte(opts))
	if e != nil {
		return out, e
	}
	v, e := m.ExportedFunction("kwvk_translate").Call(ctx, p, uint64(len(spv)), o, uint64(len(opts)))
	if e != nil {
		return out, e
	}
	n, ok := m.Memory().ReadUint32Le(uint32(v[0]))
	if !ok {
		return out, errors.New("shader translator returned invalid pointer")
	}
	b, ok := m.Memory().Read(uint32(v[0])+4, n)
	if !ok {
		return out, errors.New("shader translator returned invalid size")
	}
	if e = json.Unmarshal(b, &out); e != nil {
		return out, e
	}
	if out.Error != "" {
		return out, fmt.Errorf("SPIR-V: %s", out.Error)
	}
	return out, nil
}
