package usb

import (
	"bytes"
	"context"
	"encoding/binary"
	"github.com/tetratelabs/wazero/api"
	"sync"
	"testing"
	"time"
)

type memFixture struct {
	api.Memory
	b []byte
}

func (m *memFixture) Read(off, n uint32) ([]byte, bool) {
	if uint64(off)+uint64(n) > uint64(len(m.b)) {
		return nil, false
	}
	return m.b[off : off+n], true
}
func (m *memFixture) Size() uint32 { return uint32(len(m.b)) }

type loop struct {
	mu   sync.Mutex
	data []byte
}

func (*loop) Reset(context.Context) error { return nil }
func (*loop) Close() error                { return nil }
func (*loop) Speed() uint32               { return 3 }
func (l *loop) Transfer(ctx context.Context, t *Transfer) (int, error) {
	if t.Endpoint == 0x83 {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if t.Type == 0 {
		return copy(t.Data, []byte{18, 1, 0, 2}), nil
	}
	if t.in() {
		copy(t.Data, l.data)
	} else {
		l.data = append([]byte(nil), t.Data...)
	}
	for i := range t.Packets {
		t.Packets[i].Actual = t.Packets[i].Length
	}
	return len(t.Data), nil
}
func TestTransferABI(t *testing.T) {
	c, e := New(4)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	irq := make(chan struct{}, 16)
	c.SetIRQ(func(i uint32) {
		if i != 13 {
			t.Errorf("IRQ %d", i)
		}
		select {
		case irq <- struct{}{}:
		default:
		}
	})
	if e = c.Attach(0, &loop{}); e != nil {
		t.Fatal(e)
	}
	m := &memFixture{b: make([]byte, 2048)}
	a := func(name string, args ...uint64) int {
		v, _ := c.Call(context.Background(), "wasm_driver_usb_"+name, m, args)
		return int(int64(v))
	}
	if a("init") != 4 || a("changed") != 1 || a("port", 0) != 263 {
		t.Fatal("attach")
	}
	le := binary.LittleEndian
	submit := func(id uint32, typ, ep byte) {
		h := m.b[16:]
		clear(h[:80])
		le.PutUint32(h, id)
		h[5] = ep
		h[6] = typ
		le.PutUint32(h[8:], 8)
		le.PutUint32(h[12:], 2)
		le.PutUint32(h[16:], 64)
		le.PutUint64(h[48:], 512)
		le.PutUint32(h[56:], 3)
		le.PutUint64(h[64:], 600)
		le.PutUint32(h[72:], 5)
		if typ == 0 {
			le.PutUint64(h[32:], 700)
			copy(m.b[700:], []byte{128, 6, 0, 1, 0, 0, 8, 0})
		}
		if typ == 1 {
			le.PutUint64(h[40:], 800)
			le.PutUint32(h[24:], 2)
			clear(m.b[800:832])
			le.PutUint32(m.b[804:], 4)
			le.PutUint32(m.b[816:], 4)
			le.PutUint32(m.b[820:], 4)
		}
		if got := a("submit", 16); got != 0 {
			t.Fatalf("submit %d: %d", id, got)
		}
	}
	reap := func(id uint32, n int, status int32) {
		deadline := time.After(time.Second)
		for a("reap", 1024, 1) == 0 {
			select {
			case <-irq:
			case <-deadline:
				t.Fatal("reap timeout")
			}
		}
		p := m.b[1024:]
		if le.Uint32(p) != id || int(le.Uint32(p[8:])) != n || int32(le.Uint32(p[4:])) != status {
			t.Fatalf("completion %x", p[:16])
		}
	}
	submit(1, 0, 0)
	reap(1, 4, 0)
	if !bytes.Equal(m.b[512:515], []byte{18, 1, 0}) || m.b[600] != 2 {
		t.Fatal("control scatter")
	}
	copy(m.b[512:515], "abc")
	copy(m.b[600:605], "defgh")
	submit(2, 2, 1)
	reap(2, 8, 0)
	clear(m.b[512:515])
	clear(m.b[600:605])
	submit(3, 3, 0x82)
	reap(3, 8, 0)
	if string(m.b[512:515])+string(m.b[600:605]) != "abcdefgh" {
		t.Fatal("bulk/interrupt loopback")
	}
	submit(4, 1, 0x81)
	reap(4, 8, 0)
	if le.Uint32(m.b[808:]) != 4 || le.Uint32(m.b[824:]) != 4 {
		t.Fatal("iso packet lengths")
	}
	submit(5, 3, 0x83)
	a("cancel", 5)
	submit(6, 3, 0x83)
	if e := c.Detach(0); e != nil {
		t.Fatal(e)
	}
	reap(6, 0, -108)
	if a("changed") != 1 || a("port", 0) != 256 {
		t.Fatal("detach")
	}
}
