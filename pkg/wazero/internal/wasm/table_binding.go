package wasm

import "github.com/tetratelabs/wazero/api"

// BindTableFunction temporarily replaces a slot in the sole imported table
// of a single-function module. The caller must own the table exclusively,
// never copy the temporary reference elsewhere and restore it before closing
// the module. This is intentionally not part of the public api.Module API.
func (m *ModuleInstance) BindTableFunction(source api.Module, slot uint32, name string, params, results []api.ValueType) (restore func(), ok bool) {
	block, ok := source.(*ModuleInstance)
	if !ok || block.s != m.s || len(m.Tables) != 1 || len(block.Tables) != 1 || block.Tables[0] != m.Tables[0] {
		return nil, false
	}
	t, src := m.Tables[0], block.Source
	if t.Type != RefTypeFuncref || uint64(slot) >= uint64(len(t.References)) ||
		src.ImportTableCount != 1 || src.ImportFunctionCount != 0 || len(src.CodeSection) != 1 ||
		src.CodeSection[0].usesTableReferences || len(src.ElementSection) != 0 || src.StartSection != nil ||
		block.MemoryInstance == nil || block.MemoryInstance.Shared {
		return nil, false
	}
	exp := block.Exports[name]
	if exp == nil || exp.Type != ExternTypeFunc || exp.Index != 0 ||
		!src.TypeSection[src.FunctionSection[0]].EqualsSignature(FromApiValueType(params), FromApiValueType(results)) {
		return nil, false
	}
	for _, g := range block.Globals {
		if g.Type.ValType != ValueTypeI32 && g.Type.ValType != ValueTypeI64 {
			return nil, false
		}
	}

	// The importer was just instantiated. Transfer its permanent table pin
	// to the slot, retaining the owner of the raw function pointer until undo.
	t.involvingModuleInstancesMutex.Lock()
	defer t.involvingModuleInstancesMutex.Unlock()
	last := len(t.involvingModuleInstances) - 1
	if last <= 0 || t.involvingModuleInstances[last] != block || t.scopedFunctions[slot] != nil {
		return nil, false
	}
	if t.scopedFunctions == nil {
		t.scopedFunctions = make(map[Index]*ModuleInstance)
	}
	previous := t.References[slot]
	ref := block.Engine.FunctionInstanceReference(exp.Index)
	t.scopedFunctions[slot] = block
	t.involvingModuleInstances[last] = nil
	t.involvingModuleInstances = t.involvingModuleInstances[:last]
	t.References[slot] = ref
	return func() {
		t.involvingModuleInstancesMutex.Lock()
		defer t.involvingModuleInstancesMutex.Unlock()
		if t.scopedFunctions[slot] == block {
			t.References[slot] = previous
			delete(t.scopedFunctions, slot)
		}
	}, true
}
