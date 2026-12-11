package vsock

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"
)

func TestCreditDeadlineAndSnapshot(t *testing.T) {
	h := New(nil)
	defer h.Close()
	h.Init(3, 8192)
	c, err := h.Adopt(StreamState{LocalPort: 564, RemotePort: 88, PeerBufAlloc: 3})
	if err != nil {
		t.Fatal(err)
	}
	c.SetWriteDeadline(time.Now().Add(20 * time.Millisecond))
	n, err := c.Write([]byte("12345"))
	if n != 3 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(n, err)
	}
	c.SetWriteDeadline(time.Time{})
	buf := make([]byte, 8192)
	if n := h.Recv(buf); n != headerSize+3 || string(buf[headerSize:n]) != "123" {
		t.Fatal(n, string(buf[:57]))
	}
	h.Recv(buf)
	hdr := make([]byte, 44)
	le.PutUint64(hdr, 3)
	le.PutUint64(hdr[8:], 2)
	le.PutUint32(hdr[16:], 88)
	le.PutUint32(hdr[20:], 564)
	le.PutUint16(hdr[28:], 1)
	le.PutUint32(hdr[36:], 3)
	le.PutUint32(hdr[40:], 3)
	le.PutUint16(hdr[30:], creditUpdate)
	h.Send(hdr, nil)
	n, err = c.Write([]byte("45"))
	if n != 2 || err != nil {
		t.Fatal(n, err)
	}
	le.PutUint32(hdr[24:], 2)
	le.PutUint16(hdr[30:], data)
	h.Send(hdr, []byte("ok"))
	if _, err := c.State(); err == nil {
		t.Fatal("snapshot accepted pending bytes")
	}
	if _, err = io.ReadFull(c, buf[:2]); err != nil || string(buf[:2]) != "ok" {
		t.Fatal(err)
	}
	state, err := c.State()
	if err != nil || state.FwdCnt != 2 || state.TxCnt != 5 {
		t.Fatal(state, err)
	}
	done := make(chan error, 1)
	go func() { _, err := c.Read(buf); done <- err }()
	c.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
	if e := <-done; !errors.Is(e, os.ErrDeadlineExceeded) {
		t.Fatal(e)
	}
	v, ok := h.Call(context.Background(), "wasm_driver_vsock_keep", nil, []uint64{88, 564})
	if !ok || v != 1 {
		t.Fatal(v)
	}
}
