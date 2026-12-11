package wisp

import (
	"context"
	"errors"
	"golang.org/x/net/websocket"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestMultiplexAndCredit(t *testing.T) {
	ws := httptest.NewServer(websocket.Handler(func(c *websocket.Conn) {
		defer c.Close()
		if e := websocket.Message.Send(c, packet(3, 0, le.AppendUint32(nil, 1))); e != nil {
			return
		}
		for {
			var b []byte
			if e := websocket.Message.Receive(c, &b); e != nil {
				return
			}
			if len(b) < 5 {
				return
			}
			switch b[0] {
			case 1:
				if len(b) < 8 || string(b[8:]) != "test.invalid" || le.Uint16(b[6:]) != 8888 {
					t.Errorf("CONNECT %x", b)
					return
				}
			case 2:
				if e := websocket.Message.Send(c, b); e != nil {
					return
				}
			}
		}
	}))
	defer ws.Close()
	c, e := New("ws" + strings.TrimPrefix(ws.URL, "http") + "/")
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	tcp, e := c.DialContext(t.Context(), "tcp", "test.invalid:8888")
	if e != nil {
		t.Fatal(e)
	}
	defer tcp.Close()
	udp, e := c.DialContext(t.Context(), "udp", "test.invalid:8888")
	if e != nil {
		t.Fatal(e)
	}
	defer udp.Close()
	var p [4]byte
	if _, e = tcp.Write([]byte("tcp1")); e != nil {
		t.Fatal(e)
	}
	if _, e = io.ReadFull(tcp, p[:]); e != nil || string(p[:]) != "tcp1" {
		t.Fatalf("tcp %q %v", p, e)
	}
	tcp.SetWriteDeadline(time.Now().Add(20 * time.Millisecond))
	if _, e = tcp.Write([]byte("tcp2")); !errors.Is(e, os.ErrDeadlineExceeded) {
		t.Fatal("expected credit timeout", e)
	}
	for _, s := range []string{"first", "next"} {
		if _, e = udp.Write([]byte(s)); e != nil {
			t.Fatal(e)
		}
	}
	for _, s := range []string{"firs", "next"} {
		if n, e := udp.Read(p[:]); e != nil || n != 4 || string(p[:]) != s {
			t.Fatalf("udp %q %v", p, e)
		}
	}
}
func TestCancelPendingHandshakes(t *testing.T) {
	wait := make(chan struct{})
	established := make(chan struct{})
	ws := httptest.NewServer(websocket.Handler(func(c *websocket.Conn) { defer c.Close(); close(established); <-wait }))
	defer ws.Close()
	defer close(wait)
	c, e := New("ws" + strings.TrimPrefix(ws.URL, "http"))
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	done := make(chan error, 1)
	go func() { _, e := c.DialContext(t.Context(), "tcp", "a:1"); done <- e }()
	<-established
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, e = c.DialContext(ctx, "udp", "b:2"); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(e)
	}
	c.Close()
	select {
	case e = <-done:
		if e == nil {
			t.Fatal("blocked handshake succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("close did not unblock handshake")
	}
}
