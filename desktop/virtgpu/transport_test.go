package virtgpu

import (
	"encoding/json"
	"testing"

	"github.com/tetratelabs/wazero/api"
	"unkernel/desktop/display"
)

type memoryFixture struct {
	api.Memory
	data []byte
}

func (m *memoryFixture) Read(o, n uint32) ([]byte, bool) {
	if uint64(o)+uint64(n) > uint64(len(m.data)) {
		return nil, false
	}
	return m.data[o : o+n], true
}
func (m *memoryFixture) Size() uint32 { return uint32(len(m.data)) }
func TestSplitQueueAndReset(t *testing.T) {
	m := &memoryFixture{data: make([]byte, 65536)}
	v := New(display.New(display.Size{Width: 800, Height: 600}))
	defer v.Close()
	call := func(n string, a ...uint64) uint64 {
		x, ok := v.Call(t.Context(), "wasm_driver_virtio_"+n, m, a)
		if !ok {
			t.Fatal(n)
		}
		return x
	}
	if call("init", 0) != 16 || call("set_features", 0, features) != 0 {
		t.Fatal("virtio negotiation")
	}
	// A split available ring may be 2-byte aligned. Split a fenced command over two descriptors.
	const desc, avail, used = 0x100, 0x202, 0x300
	if call("queue_set", 0, 0, 4, desc, avail, used) != 0 {
		t.Fatal("split ring")
	}
	add := func(i int, addr, n uint32, flags, next uint16) {
		b := m.data[desc+16*i:]
		le.PutUint64(b, uint64(addr))
		le.PutUint32(b[8:], n)
		le.PutUint16(b[12:], flags)
		le.PutUint16(b[14:], next)
	}
	add(0, 0x400, 8, 1, 1)
	add(1, 0x480, 16, 1, 2)
	add(2, 0x800, 512, 2, 0)
	le.PutUint32(m.data[0x400:], 0x100)
	le.PutUint32(m.data[0x404:], 3)
	le.PutUint64(m.data[0x480:], 1234)
	le.PutUint32(m.data[0x488:], 5)
	m.data[0x48c] = 2
	le.PutUint16(m.data[avail+2:], 1)
	call("notify", 0, 0)
	if le.Uint16(m.data[used+2:]) != 1 || le.Uint32(m.data[used+8:]) != 408 || le.Uint32(m.data[0x800:]) != 0x1101 || le.Uint64(m.data[0x808:]) != 1234 || le.Uint32(m.data[0x820:]) != 800 || call("interrupt", 0) != 1 {
		t.Fatal("bad used entry, fence or mode")
	}
	snap := map[string]json.RawMessage{}
	if e := v.SaveState(snap); e != nil {
		t.Fatal(e)
	}
	other := New(nil)
	defer other.Close()
	if e := other.RestoreState(snap); e != nil {
		t.Fatal(e)
	}
	if other.queues[0].Last != 1 {
		t.Fatal("queue cursor lost")
	}
	add(0, 0, 0, 1, 0)
	le.PutUint16(m.data[avail+2:], 2)
	call("notify", 0, 0)
	if v.status&64 == 0 || v.queues[0] != nil {
		t.Fatal("invalid descriptor chain did not stop the device")
	}
	call("status", 0, 0)
	if v.status != 0 || v.accepted != 0 {
		t.Fatal("transport reset failed")
	}
}
