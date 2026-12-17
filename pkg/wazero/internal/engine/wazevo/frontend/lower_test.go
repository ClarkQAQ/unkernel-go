package frontend

import (
	"testing"
	"unsafe"

	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/internal/engine/wazevo/ssa"
	"github.com/tetratelabs/wazero/internal/engine/wazevo/wazevoapi"
	"github.com/tetratelabs/wazero/internal/testing/require"
	"github.com/tetratelabs/wazero/internal/wasm"
)

func TestForwardDispatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		header      []byte
		next        []byte
		interrupt   bool
		headerPreds int
	}{
		{"forward", nil, []byte{0x42, 1}, false, 1},
		{"default", nil, []byte{0x42, 0x7f}, false, 1},
		{"backward", nil, []byte{0x42, 0}, false, 2},
		{"wrap to zero", nil, []byte{0x42, 0x80, 0x80, 0x80, 0x80, 16}, false, 2},
		{"variable", nil, []byte{0x20, 1}, false, 2},
		{"assignment", []byte{0x42, 0, 0x21, 0}, []byte{0x42, 1}, false, 2},
		{"termination", nil, []byte{0x42, 1}, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Case zero changes the state and jumps back to the dispatch
			// loop. Case one (also the default) exits.
			body := append([]byte{wasm.OpcodeLoop, 0x40}, tc.header...)
			body = append(body, wasm.OpcodeBlock, 0x40, wasm.OpcodeBlock, 0x40,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeI32WrapI64, wasm.OpcodeBrTable, 2, 0, 1, 1, wasm.OpcodeEnd)
			body = append(body, tc.next...)
			body = append(body, wasm.OpcodeLocalSet, 0, wasm.OpcodeBr, 1, wasm.OpcodeEnd, wasm.OpcodeEnd, wasm.OpcodeEnd)
			m := &wasm.Module{
				TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI64, wasm.ValueTypeI64}}},
				FunctionSection: []wasm.Index{0},
				CodeSection:     []wasm.Code{{Body: body}},
			}
			require.NoError(t, m.Validate(api.CoreFeaturesV2))
			b := ssa.NewBuilder()
			offsets := wazevoapi.NewModuleContextOffsetData(m, false)
			c := NewFrontendCompiler(m, b, &offsets, tc.interrupt, false, false)
			c.Init(0, 0, &m.TypeSection[0], nil, body, false, 0)
			c.LowerToSSA()
			require.Equal(t, tc.headerPreds, b.EntryBlock().Succ(0).Preds())
			b.RunPasses()
		})
	}
}

func Test_Offsets(t *testing.T) {
	var memInstance wasm.MemoryInstance
	require.Equal(t, int(unsafe.Offsetof(memInstance.Buffer)), memoryInstanceBufOffset)
	var tableInstance wasm.TableInstance
	require.Equal(t, int(unsafe.Offsetof(tableInstance.References)), tableInstanceBaseAddressOffset)

	var dataInstance wasm.DataInstance
	var elementInstance wasm.ElementInstance

	require.Equal(t, int(unsafe.Sizeof(dataInstance)), elementOrDataInstanceSize)
	require.Equal(t, int(unsafe.Sizeof(elementInstance)), elementOrDataInstanceSize)
}
