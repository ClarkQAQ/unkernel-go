package wasm

import (
	"testing"

	"github.com/tetratelabs/wazero/api"
)

func TestScopedTableReferences(t *testing.T) {
	table := &TableInstance{Type: RefTypeFuncref, References: []Reference{77}}
	owner := &ModuleInstance{Tables: []*TableInstance{table}, s: newStore()}
	table.involvingModuleInstances = []*ModuleInstance{owner}
	var stale func()
	for i := 0; i < 1024; i++ {
		ref := Reference(i + 100)
		block := &ModuleInstance{
			s: owner.s, Tables: owner.Tables, MemoryInstance: &MemoryInstance{},
			Source: &Module{
				ImportTableCount: 1, CodeSection: []Code{{}}, FunctionSection: []Index{0},
				TypeSection: []FunctionType{{Results: []ValueType{ValueTypeI64}}},
			},
			Exports: map[string]*Export{"f": {Type: ExternTypeFunc, Index: 0}},
			Engine:  &mockModuleEngine{functionRefs: map[Index]Reference{0: ref}},
		}
		table.involvingModuleInstances = append(table.involvingModuleInstances, block)
		results := []api.ValueType{api.ValueTypeI64}
		if _, ok := owner.BindTableFunction(block, 1, "f", nil, results); ok {
			t.Fatal("accepted an invalid index")
		}
		if _, ok := owner.BindTableFunction(block, 0, "f", nil, nil); ok {
			t.Fatal("accepted a mismatched signature")
		}
		restore, ok := owner.BindTableFunction(block, 0, "f", nil, results)
		if !ok {
			t.Fatal("binding failed")
		}
		if stale != nil {
			stale()
		}
		if table.References[0] != ref || table.scopedFunctions[0] != block || len(table.involvingModuleInstances) != 1 {
			t.Fatal("binding not retained by its slot")
		}
		restore()
		if len(table.scopedFunctions) != 0 || table.References[0] != 77 || table.involvingModuleInstances[:2][1] != nil {
			t.Fatal("restored table still retains the block")
		}
		stale = restore
	}
}
