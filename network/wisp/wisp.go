// Package wisp multiplexes guest TCP and UDP connections over a Wisp v1 WebSocket.
package wisp

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"golang.org/x/net/websocket"
)

var le = binary.LittleEndian

type Client struct {
	config        *websocket.Config
	mu            sync.Mutex
	openGate      chan struct{}
	life          context.Context
	cancel        context.CancelFunc
	ws            *websocket.Conn
	next, initial uint32
	streams       map[uint32]*stream
	closed        bool
}

func New(server string) (*Client, error) {
	u, e := url.Parse(server)
	if e != nil || u.Host == "" || (u.Scheme != "ws" && u.Scheme != "wss") {
		return nil, errors.New("Wisp requires a ws or wss endpoint")
	}
	origin := "http://" + u.Host
	if u.Scheme == "wss" {
		origin = "https://" + u.Host
	}
	cfg, e := websocket.NewConfig(u.String(), origin)
	if e != nil {
		return nil, e
	}
	life, cancel := context.WithCancel(context.Background())
	return &Client{config: cfg, streams: make(map[uint32]*stream), openGate: make(chan struct{}, 1), life: life, cancel: cancel}, nil
}

func (c *Client) connect(ctx context.Context) (*websocket.Conn, error) {
	select {
	case c.openGate <- struct{}{}:
		defer func() { <-c.openGate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.life.Done():
		return nil, net.ErrClosed
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelOnClose := context.AfterFunc(c.life, cancel)
	defer cancelOnClose()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, net.ErrClosed
	}
	if c.ws != nil {
		ws := c.ws
		c.mu.Unlock()
		return ws, nil
	}
	c.mu.Unlock()
	ws, e := c.config.DialContext(ctx)
	if e != nil {
		return nil, e
	}
	stop := context.AfterFunc(ctx, func() { ws.Close() })
	var hello []byte
	if e = websocket.Message.Receive(ws, &hello); !stop() || e != nil {
		ws.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, e
	}
	if len(hello) != 9 || hello[0] != 3 || le.Uint32(hello[1:]) != 0 {
		ws.Close()
		return nil, errors.New("invalid Wisp v1 greeting")
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		ws.Close()
		return nil, net.ErrClosed
	}
	c.ws = ws
	c.initial = le.Uint32(hello[5:])
	c.mu.Unlock()
	go c.read(ws)
	return ws, nil
}

func packet(op byte, id uint32, p []byte) []byte {
	b := make([]byte, 5+len(p))
	b[0] = op
	le.PutUint32(b[1:], id)
	copy(b[5:], p)
	return b
}
func (c *Client) read(ws *websocket.Conn) {
	defer func() {
		ws.Close()
		c.mu.Lock()
		if c.ws == ws {
			c.ws = nil
			for _, s := range c.streams {
				s.finish(net.ErrClosed)
			}
			clear(c.streams)
		}
		c.mu.Unlock()
	}()
	for {
		var p []byte
		if websocket.Message.Receive(ws, &p) != nil || len(p) < 5 {
			return
		}
		c.mu.Lock()
		s := c.streams[le.Uint32(p[1:])]
		if s != nil && s.ws == ws {
			switch p[0] {
			case 2:
				s.data = append(s.data, p[5:])
			case 3:
				if len(p) == 9 {
					s.credit = le.Uint32(p[5:])
				}
			case 4:
				if len(p) > 5 && p[5] > 2 {
					s.finish(fmt.Errorf("Wisp closed stream (reason %#x)", p[5]))
				} else {
					s.finish(io.EOF)
				}
				delete(c.streams, s.id)
			}
			s.notify()
		}
		c.mu.Unlock()
	}
}
func (c *Client) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	kind := byte(1)
	switch network {
	case "tcp", "tcp4", "tcp6":
	case "udp", "udp4", "udp6":
		kind = 2
	default:
		return nil, fmt.Errorf("Wisp: unknown network %s", network)
	}
	host, p, e := net.SplitHostPort(address)
	if e != nil {
		return nil, e
	}
	port, e := strconv.ParseUint(p, 10, 16)
	if e != nil {
		return nil, e
	}
	ws, e := c.connect(ctx)
	if e != nil {
		return nil, e
	}
	c.mu.Lock()
	if c.closed || c.ws != ws {
		c.mu.Unlock()
		return nil, net.ErrClosed
	}
	for {
		c.next++
		if c.next != 0 && c.streams[c.next] == nil {
			break
		}
	}
	s := &stream{client: c, ws: ws, id: c.next, udp: kind == 2, addr: address, credit: c.initial, changed: make(chan struct{})}
	c.streams[s.id] = s
	c.mu.Unlock()
	req := le.AppendUint16([]byte{kind}, uint16(port))
	req = append(req, host...)
	if e = websocket.Message.Send(ws, packet(1, s.id, req)); e != nil {
		s.Close()
		return nil, e
	}
	return s, nil
}

// Wisp resolves names at CONNECT. Use the gateway's RemoteDNS option.
func (c *Client) LookupIPv4(context.Context, string) ([]netip.Addr, error) {
	return nil, errors.New("Wisp has no DNS service; configure RemoteDNS")
}
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	c.cancel()
	ws := c.ws
	c.mu.Unlock()
	if ws != nil {
		return ws.Close()
	}
	return nil
}

type stream struct {
	client          *Client
	ws              *websocket.Conn
	id              uint32
	udp             bool
	addr            string
	credit          uint32
	changed         chan struct{}
	data            [][]byte
	err             error
	readBy, writeBy time.Time
	writeMu         sync.Mutex
}

func (s *stream) notify() { close(s.changed); s.changed = make(chan struct{}) }
func (s *stream) finish(e error) {
	if s.err == nil {
		s.err = e
		s.notify()
	}
}
func (s *stream) wait(t time.Time) error {
	if !t.IsZero() && !time.Now().Before(t) {
		return os.ErrDeadlineExceeded
	}
	ch := s.changed
	s.client.mu.Unlock()
	defer s.client.mu.Lock()
	if t.IsZero() {
		<-ch
		return nil
	}
	timer := time.NewTimer(time.Until(t))
	defer timer.Stop()
	select {
	case <-ch:
		return nil
	case <-timer.C:
		return os.ErrDeadlineExceeded
	}
}
func (s *stream) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	c := s.client
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(s.data) == 0 {
		if s.err != nil {
			return 0, s.err
		}
		if e := s.wait(s.readBy); e != nil {
			return 0, e
		}
	}
	p := s.data[0]
	n := copy(b, p)
	if s.udp || n == len(p) {
		s.data[0] = nil
		s.data = s.data[1:]
	} else {
		s.data[0] = p[n:]
	}
	return n, nil
}
func (s *stream) Write(b []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	total := 0
	for total < len(b) || s.udp && len(b) == 0 {
		c := s.client
		c.mu.Lock()
		for !s.udp && s.credit == 0 && s.err == nil {
			if e := s.wait(s.writeBy); e != nil {
				c.mu.Unlock()
				return total, e
			}
		}
		if s.err != nil {
			e := s.err
			c.mu.Unlock()
			return total, e
		}
		if !s.writeBy.IsZero() && !time.Now().Before(s.writeBy) {
			c.mu.Unlock()
			return total, os.ErrDeadlineExceeded
		}
		if !s.udp {
			s.credit--
		}
		c.mu.Unlock()
		n := len(b) - total
		if !s.udp {
			n = min(n, 16<<10)
		}
		if e := websocket.Message.Send(s.ws, packet(2, s.id, b[total:total+n])); e != nil {
			return total, e
		}
		total += n
		if s.udp {
			break
		}
	}
	return total, nil
}
func (s *stream) Close() error {
	c := s.client
	c.mu.Lock()
	if s.err != nil {
		c.mu.Unlock()
		return nil
	}
	s.finish(net.ErrClosed)
	delete(c.streams, s.id)
	c.mu.Unlock()
	return websocket.Message.Send(s.ws, packet(4, s.id, []byte{2}))
}

type address string

func (a address) Network() string      { return "wisp" }
func (a address) String() string       { return string(a) }
func (s *stream) LocalAddr() net.Addr  { return s.ws.LocalAddr() }
func (s *stream) RemoteAddr() net.Addr { return address(s.addr) }
func (s *stream) SetReadDeadline(t time.Time) error {
	s.client.mu.Lock()
	defer s.client.mu.Unlock()
	s.readBy = t
	s.notify()
	return nil
}
func (s *stream) SetWriteDeadline(t time.Time) error {
	s.client.mu.Lock()
	defer s.client.mu.Unlock()
	s.writeBy = t
	s.notify()
	return nil
}
func (s *stream) SetDeadline(t time.Time) error {
	s.client.mu.Lock()
	defer s.client.mu.Unlock()
	s.readBy = t
	s.writeBy = t
	s.notify()
	return nil
}
