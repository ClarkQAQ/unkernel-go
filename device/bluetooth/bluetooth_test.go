package bluetooth

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"github.com/tetratelabs/wazero/api"
	"io"
	"net"
	"testing"
	"time"
)

type memory struct {
	api.Memory
	b []byte
}

func (m *memory) Read(off, n uint32) ([]byte, bool) {
	if uint64(off)+uint64(n) > uint64(len(m.b)) {
		return nil, false
	}
	return m.b[off : off+n], true
}
func TestH4Controller(t *testing.T) {
	d := New()
	defer d.Close()
	r, w := net.Pipe()
	defer w.Close()
	irq := make(chan struct{}, 8)
	d.SetIRQ(func(i uint32) {
		if i != 14 {
			t.Errorf("IRQ %d", i)
		}
		select {
		case irq <- struct{}{}:
		default:
		}
	})
	m := &memory{b: make([]byte, 128)}
	call := func(n string, a ...uint64) uint64 {
		v, _ := d.Call(context.Background(), "wasm_driver_bt_"+n, m, a)
		return v
	}
	if err := d.Attach(r, BusUART); err != nil {
		t.Fatal(err)
	}
	if call("init") != 1 {
		t.Fatal("controller init")
	}
	status := call("status")
	id := status >> 16
	if id == 0 || status&4 == 0 || call("info", id) != uint64(BusUART) {
		t.Fatal("status", status)
	}
	cmd := []byte{1, 3, 12, 0}
	copy(m.b, cmd)
	if call("send", id, 0, 4) != 0 {
		t.Fatal("send")
	}
	w.SetDeadline(time.Now().Add(2 * time.Second))
	got, e := readH4(w)
	if e != nil || !bytes.Equal(got, cmd) {
		t.Fatal(got, e)
	}
	p := []byte{4, 14, 4, 1, 3, 12, 0}
	if _, e := w.Write(p); e != nil {
		t.Fatal(e)
	}
	deadline := time.After(2 * time.Second)
	for call("rx_len", id) == 0 {
		select {
		case <-irq:
		case <-deadline:
			t.Fatal("rx timeout")
		}
	}
	if n := call("recv", id, 0, 3); n != uint64(len(p)) || !bytes.Equal(m.b[:3], p[:3]) {
		t.Fatal("partial recv", n)
	}
	s := map[string]json.RawMessage{}
	if e := d.SaveState(s); e != nil {
		t.Fatal(e)
	}
	if e := d.RestoreState(s); e != nil {
		t.Fatal(e)
	}
	if call("status")>>16 == id {
		t.Fatal("stale controller ID")
	}
}
func TestVirtualLE(t *testing.T) {
	observed := make(chan []byte, 1)
	c := openLE(func(ctx context.Context, emit func(peripheral)) error {
		emit(peripheral{id: "battery-device", name: "battery", rssi: -47, connect: func(context.Context) (*gattConnection, error) {
			ch := characteristic{uuid: "2a19", props: 10, read: func(context.Context) ([]byte, error) { return []byte{91}, nil }, write: func(_ context.Context, b []byte, _ bool) error { observed <- bytes.Clone(b); return nil }}
			return &gattConnection{services: []service{{"180f", []characteristic{ch}}}, close: func() error { return nil }}, nil
		}})
		<-ctx.Done()
		return ctx.Err()
	})
	defer c.Close()
	c.SetDeadline(time.Now().Add(4 * time.Second))
	send := func(b []byte) {
		if _, e := c.Write(b); e != nil {
			t.Fatal(e)
		}
	}
	cmd := func(op uint16, p ...byte) { send(join([]byte{1}, u16(op), []byte{byte(len(p))}, p)) }
	recv := func() []byte {
		p, e := readH4(c)
		if e != nil {
			t.Fatal(e)
		}
		return p
	}
	cmd(0x0c03)
	if p := recv(); !bytes.Equal(p, []byte{4, 14, 4, 1, 3, 12, 0}) {
		t.Fatal("reset event", p)
	}
	cmd(0x200c, 1, 1)
	recv()
	report := recv()
	if len(report) < 14 || report[3] != 2 {
		t.Fatal("advertisement", report)
	}
	params := make([]byte, 25)
	copy(params[6:12], report[7:13])
	params[5] = 1
	binary.LittleEndian.PutUint16(params[13:], 24)
	binary.LittleEndian.PutUint16(params[19:], 500)
	cmd(0x200d, params...)
	recv()
	connected := recv()
	if connected[3] != 1 || connected[4] != 0 {
		t.Fatal("connection", connected)
	}
	handle := word(connected[5:])
	att := func(p []byte) []byte {
		frame := join(u16(uint16(len(p))), []byte{4, 0}, p)
		send(join([]byte{2}, u16(handle|0x2000), u16(uint16(len(frame))), frame))
		credits := recv()
		if credits[1] != 19 {
			t.Fatal("missing ACL credit", credits)
		}
		return recv()[9:]
	}
	if p := att([]byte{16, 1, 0, 0xff, 0xff, 0, 0x28}); !bytes.Equal(p, []byte{17, 6, 1, 0, 3, 0, 15, 24}) {
		t.Fatal("service discovery", p)
	}
	if p := att([]byte{10, 3, 0}); !bytes.Equal(p, []byte{11, 91}) {
		t.Fatal("read", p)
	}
	if p := att([]byte{18, 3, 0, 33}); !bytes.Equal(p, []byte{19}) {
		t.Fatal("write", p)
	}
	if b := <-observed; !bytes.Equal(b, []byte{33}) {
		t.Fatal(b)
	}
}
func TestFrameLength(t *testing.T) {
	for _, p := range [][]byte{{1, 3, 12, 0}, {4, 14, 1, 4}, {2, 1, 32, 2, 0, 4, 0}, {3, 1, 0, 1, 2}, {5, 1, 0, 1, 0x40, 2}} {
		v, e := readH4(bytes.NewReader(p))
		if e != nil || !bytes.Equal(v, p) {
			t.Fatal(v, e)
		}
	}
	if _, e := readH4(bytes.NewReader([]byte{4, 14})); e != io.ErrUnexpectedEOF {
		t.Fatal(e)
	}
}
