// Package vsock implements the stream transport shared by the kwvsock driver and host.
package vsock

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/tetratelabs/wazero/api"
)

const (
	headerSize    = 44
	window        = 256 << 10
	request       = 1
	response      = 2
	reset         = 3
	shutdown      = 4
	data          = 5
	creditUpdate  = 6
	creditRequest = 7
)

var le = binary.LittleEndian
var ErrRefused = errors.New("vsock: connection refused")

type ports struct{ local, remote uint32 }

type Host struct {
	mu                               sync.Mutex
	cid, rxMax, maxPayload, nextPort uint32
	conns                            map[ports]*Conn
	listen                           map[uint32]*Listener
	packets                          [][]byte
	raise                            func()
	ready                            chan struct{}
	initialized, closed              bool
}

func New(raise func()) *Host {
	return &Host{cid: 3, maxPayload: 16384, nextPort: 49152, conns: make(map[ports]*Conn), listen: make(map[uint32]*Listener), ready: make(chan struct{}), raise: raise}
}

func (h *Host) SetIRQ(raise func(uint32)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.raise = func() { raise(6) }
}

func (h *Host) Init(cid, rxMax uint32) int32 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || rxMax <= headerSize {
		return -19
	}
	h.cid, h.rxMax, h.maxPayload = cid, rxMax, min(rxMax-headerSize, 65536)
	if !h.initialized {
		h.initialized = true
		close(h.ready)
	}
	return 0
}

func (h *Host) packet(p ports, op uint16, flags, alloc, fwd uint32, b []byte) {
	if h.closed {
		return
	}
	out := make([]byte, headerSize+len(b))
	le.PutUint64(out, 2)
	le.PutUint64(out[8:], uint64(h.cid))
	le.PutUint32(out[16:], p.local)
	le.PutUint32(out[20:], p.remote)
	le.PutUint32(out[24:], uint32(len(b)))
	le.PutUint16(out[28:], 1)
	le.PutUint16(out[30:], op)
	le.PutUint32(out[32:], flags)
	le.PutUint32(out[36:], alloc)
	le.PutUint32(out[40:], fwd)
	copy(out[headerSize:], b)
	h.packets = append(h.packets, out)
	if h.raise != nil {
		h.raise()
	}
}

func (h *Host) RxLen() int32 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.packets) == 0 {
		return 0
	}
	return int32(len(h.packets[0]))
}

func (h *Host) Recv(buf []byte) int32 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.packets) == 0 {
		return 0
	}
	p := h.packets[0]
	copy(buf, p)
	h.packets[0] = nil
	h.packets = h.packets[1:]
	return int32(len(p))
}

func (h *Host) Send(hdr, payload []byte) int32 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return -19
	}
	if len(hdr) < headerSize || le.Uint64(hdr) != uint64(h.cid) || le.Uint64(hdr[8:]) != 2 || le.Uint32(hdr[24:]) != uint32(len(payload)) {
		return -22
	}
	p := ports{le.Uint32(hdr[20:]), le.Uint32(hdr[16:])}
	op := le.Uint16(hdr[30:])
	c := h.conns[p]
	if le.Uint16(hdr[28:]) != 1 || c == nil && op != request {
		if op != reset {
			h.packet(p, reset, 0, 0, 0, nil)
		}
		return 0
	}
	if op == request {
		if c != nil {
			c.abort(ErrRefused, true)
			return 0
		}
		l := h.listen[p.local]
		if l == nil || len(l.q) == cap(l.q) {
			h.packet(p, reset, 0, 0, 0, nil)
			return 0
		}
		c = h.newConn(p)
		c.established = true
		c.peerWindow = le.Uint32(hdr[36:])
		c.peerFwd = le.Uint32(hdr[40:])
		c.send(response, 0, nil)
		l.q <- c
		return 0
	}
	c.peerWindow = le.Uint32(hdr[36:])
	c.peerFwd = le.Uint32(hdr[40:])
	switch op {
	case response:
		if c.established {
			c.abort(ErrRefused, true)
		} else {
			c.established = true
		}
	case reset:
		err := error(io.ErrUnexpectedEOF)
		if !c.established {
			err = ErrRefused
		} else if c.peerEOF || c.writeClosed {
			err = io.EOF
		}
		c.abort(err, false)
	case shutdown:
		flags := le.Uint32(hdr[32:])
		c.peerEOF = c.peerEOF || flags&2 != 0
		c.peerReadClosed = c.peerReadClosed || flags&1 != 0
		if c.peerReadClosed && c.peerEOF {
			c.abort(io.EOF, true)
		}
	case data:
		if !c.established || uint64(c.buf.Len())+uint64(len(payload)) > window {
			c.abort(errors.New("vsock: receive window exceeded"), true)
		} else {
			c.buf.Write(payload)
		}
	case creditRequest:
		c.send(creditUpdate, 0, nil)
	case creditUpdate:
	default:
		c.abort(fmt.Errorf("vsock: unknown opcode %d", op), true)
	}
	c.notify()
	return 0
}

func (h *Host) Call(_ context.Context, name string, mem api.Memory, a []uint64) (uint64, bool) {
	var r int32
	switch name {
	case "wasm_driver_vsock_init":
		r = h.Init(uint32(a[0]), uint32(a[1]))
	case "wasm_driver_vsock_rx_len":
		r = h.RxLen()
	case "wasm_driver_vsock_keep":
		h.mu.Lock()
		c := h.conns[ports{uint32(a[1]), uint32(a[0])}]
		kept := c != nil && c.adopted
		h.mu.Unlock()
		if kept {
			return 1, true
		}
		return 0, true
	case "wasm_driver_vsock_send":
		hdr, ok := mem.Read(uint32(a[0]), headerSize)
		if !ok {
			return uint64(uint32(0xfffffff2)), true
		}
		b, ok := mem.Read(uint32(a[1]), uint32(a[2]))
		if !ok {
			return uint64(uint32(0xfffffff2)), true
		}
		r = h.Send(hdr, b)
	case "wasm_driver_vsock_recv":
		var b []byte
		if a[0] != 0 {
			var ok bool
			b, ok = mem.Read(uint32(a[0]), uint32(a[1]))
			if !ok {
				return uint64(uint32(0xfffffff2)), true
			}
		}
		r = h.Recv(b)
	default:
		return 0, false
	}
	return uint64(uint32(r)), true
}

type Conn struct {
	adopted                                           bool
	readDeadline, writeDeadline                       time.Time
	host                                              *Host
	ports                                             ports
	event                                             chan struct{}
	buf                                               bytes.Buffer
	peerWindow, peerFwd, tx, fwd, lastFwd             uint32
	established, peerEOF, peerReadClosed, writeClosed bool
	err                                               error
}

func (h *Host) newConn(p ports) *Conn {
	c := &Conn{host: h, ports: p, event: make(chan struct{})}
	h.conns[p] = c
	return c
}

func (c *Conn) notify() { close(c.event); c.event = make(chan struct{}) }
func (c *Conn) send(op uint16, flags uint32, b []byte) {
	c.lastFwd = c.fwd
	c.host.packet(c.ports, op, flags, window, c.fwd, b)
}
func (c *Conn) abort(err error, notifyPeer bool) {
	if c.err != nil {
		return
	}
	if notifyPeer {
		c.send(reset, 0, nil)
	}
	c.err = err
	delete(c.host.conns, c.ports)
	c.notify()
}

func (h *Host) Dial(ctx context.Context, port uint32) (*Conn, error) {
	select {
	case <-h.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, net.ErrClosed
	}
	for h.listen[h.nextPort] != nil || h.conns[ports{h.nextPort, port}] != nil {
		h.advancePort()
	}
	c := h.newConn(ports{h.nextPort, port})
	h.advancePort()
	c.send(request, 0, nil)
	for !c.established && c.err == nil {
		e := c.event
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			c.Close()
			return nil, ctx.Err()
		case <-e:
		}
		h.mu.Lock()
	}
	err := c.err
	h.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (h *Host) advancePort() {
	h.nextPort++
	if h.nextPort == 0xffffffff {
		h.nextPort = 49152
	}
}

func (c *Conn) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	h := c.host
	h.mu.Lock()
	defer h.mu.Unlock()
	for c.buf.Len() == 0 {
		if c.err != nil {
			return 0, c.err
		}
		if c.peerEOF {
			return 0, io.EOF
		}
		if _, err := c.wait(c.readDeadline, 0); err != nil {
			return 0, err
		}
	}
	n, _ := c.buf.Read(b)
	c.fwd += uint32(n)
	if c.err == nil && (c.fwd-c.lastFwd >= window/4 || c.buf.Len() == 0) {
		c.send(creditUpdate, 0, nil)
	}
	return n, nil
}

func (c *Conn) Write(b []byte) (int, error) {
	h := c.host
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for n < len(b) {
		if !c.writeDeadline.IsZero() && !time.Now().Before(c.writeDeadline) {
			return n, os.ErrDeadlineExceeded
		}
		if c.err != nil {
			return n, c.err
		}
		if c.writeClosed || c.peerReadClosed {
			return n, io.ErrClosedPipe
		}
		outstanding := c.tx - c.peerFwd
		if outstanding >= c.peerWindow {
			c.send(creditRequest, 0, nil)
			for outstanding >= c.peerWindow && c.err == nil && !c.peerReadClosed && !c.writeClosed {
				retry, err := c.wait(c.writeDeadline, time.Second/2)
				if err != nil {
					return n, err
				}
				if retry && c.err == nil {
					c.send(creditRequest, 0, nil)
				}
				outstanding = c.tx - c.peerFwd
			}
			continue
		}
		size := min(len(b)-n, int(h.maxPayload), int(c.peerWindow-outstanding))
		c.send(data, 0, b[n:n+size])
		n += size
		c.tx += uint32(size)
	}
	return n, nil
}

func (c *Conn) CloseWrite() error {
	h := c.host
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	if !c.writeClosed {
		c.writeClosed = true
		c.send(shutdown, 2, nil)
		c.notify()
	}
	return nil
}

func (c *Conn) Close() error {
	h := c.host
	h.mu.Lock()
	defer h.mu.Unlock()
	c.abort(net.ErrClosed, true)
	return nil
}

type Listener struct {
	h    *Host
	port uint32
	q    chan *Conn
}

func (h *Host) Listen(port uint32) (*Listener, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, net.ErrClosed
	}
	if h.listen[port] != nil {
		return nil, fmt.Errorf("vsock: port %d already bound", port)
	}
	l := &Listener{h, port, make(chan *Conn, 128)}
	h.listen[port] = l
	return l, nil
}
func (l *Listener) AcceptConn() (*Conn, error) {
	c, ok := <-l.q
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l *Listener) Close() error {
	h := l.h
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listen[l.port] == l {
		delete(h.listen, l.port)
		close(l.q)
		for c := range l.q {
			c.abort(net.ErrClosed, true)
		}
	}
	return nil
}
func (h *Host) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	if !h.initialized {
		close(h.ready)
	}
	for _, c := range h.conns {
		c.abort(net.ErrClosed, false)
	}
	for port, l := range h.listen {
		close(l.q)
		for range l.q {
		}
		delete(h.listen, port)
	}
	h.packets = nil
	return nil
}

func (h *Host) Snapshot() (guestCID, rxMax uint32, ready, busy bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cid, h.rxMax, h.initialized, len(h.packets) != 0
}

type address struct{ cid, port uint32 }

func (a address) Network() string   { return "vsock" }
func (a address) String() string    { return fmt.Sprintf("%d:%d", a.cid, a.port) }
func (c *Conn) LocalAddr() net.Addr { return address{2, c.ports.local} }
func (c *Conn) RemoteAddr() net.Addr {
	c.host.mu.Lock()
	defer c.host.mu.Unlock()
	return address{c.host.cid, c.ports.remote}
}
func (l *Listener) Addr() net.Addr { return address{2, l.port} }
func (l *Listener) Accept() (net.Conn, error) {
	c, e := l.AcceptConn()
	if e != nil {
		return nil, e
	}
	return c, nil
}

func (c *Conn) SetDeadline(t time.Time) error {
	h := c.host
	h.mu.Lock()
	defer h.mu.Unlock()
	c.readDeadline = t
	c.writeDeadline = t
	c.notify()
	return nil
}
func (c *Conn) SetReadDeadline(t time.Time) error {
	h := c.host
	h.mu.Lock()
	defer h.mu.Unlock()
	c.readDeadline = t
	c.notify()
	return nil
}
func (c *Conn) SetWriteDeadline(t time.Time) error {
	h := c.host
	h.mu.Lock()
	defer h.mu.Unlock()
	c.writeDeadline = t
	c.notify()
	return nil
}

// wait releases the host lock while a stream is blocked. A deadline change
// wakes waiters, so an updated deadline also applies to pending I/O.
func (c *Conn) wait(deadline time.Time, retry time.Duration) (bool, error) {
	delay := retry
	timeout := false
	if !deadline.IsZero() {
		left := time.Until(deadline)
		if left <= 0 {
			return false, os.ErrDeadlineExceeded
		}
		if delay == 0 || left <= delay {
			delay = left
			timeout = true
		}
	}
	event := c.event
	c.host.mu.Unlock()
	defer c.host.mu.Lock()
	if delay == 0 {
		<-event
		return false, nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-event:
		return false, nil
	case <-timer.C:
		if timeout {
			return false, os.ErrDeadlineExceeded
		}
		return true, nil
	}
}
