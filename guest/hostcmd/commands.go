// Package hostcmd makes Go functions executable by name in the guest.
package hostcmd

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
)

type Invocation struct {
	Name           string
	Args           []string
	Env            map[string]string
	Dir            string
	PID, UID, GID  uint32
	Rows, Cols     uint16
	TTY            [3]bool
	Stdin          io.Reader
	Stdout, Stderr io.Writer
}
type Handler func(context.Context, Invocation) (uint8, error)

type Server struct {
	mu       sync.RWMutex
	handlers map[string]Handler
	listener net.Listener
	ctx      context.Context
	cancel   context.CancelFunc
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9_+][a-zA-Z0-9+_.-]{0,63}$`)

func Serve(l net.Listener, handlers map[string]Handler) (*Server, error) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{handlers: make(map[string]Handler), listener: l, ctx: ctx, cancel: cancel}
	if _, e := s.Replace(handlers); e != nil {
		cancel()
		return nil, e
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s, nil
}

// Replace installs a registry atomically. An invocation already running keeps its handler.
func (s *Server) Replace(handlers map[string]Handler) (map[string]Handler, error) {
	for name, fn := range handlers {
		if !validName.MatchString(name) || name == "kwcmd" || name == "kwbox" || fn == nil {
			return nil, fmt.Errorf("invalid guest host-command %q", name)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.handlers
	s.handlers = maps.Clone(handlers)
	return old, nil
}
func (s *Server) Names() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var names []string
	for n := range s.handlers {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}
func (s *Server) Close() error { s.cancel(); return s.listener.Close() }

type wire struct {
	c  net.Conn
	mu sync.Mutex
}

func (w *wire) send(t byte, p []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	b := make([]byte, 4+len(p))
	b[0] = t
	binary.LittleEndian.PutUint16(b[2:], uint16(len(p)))
	copy(b[4:], p)
	n, e := w.c.Write(b)
	if e == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return e
}
func (w *wire) read() (typ, flags byte, b []byte, err error) {
	var hdr [4]byte
	if _, err = io.ReadFull(w.c, hdr[:]); err != nil {
		return
	}
	b = make([]byte, binary.LittleEndian.Uint16(hdr[2:]))
	_, err = io.ReadFull(w.c, b)
	return hdr[0], hdr[1], b, err
}

type output struct {
	wire *wire
	typ  byte
}

func (o output) Write(b []byte) (int, error) {
	written := 0
	for len(b) > 0 {
		n := min(len(b), 16<<10)
		if e := o.wire.send(o.typ, b[:n]); e != nil {
			return written, e
		}
		b = b[n:]
		written += n
	}
	return written, nil
}

type input struct {
	wire     *wire
	ctx      context.Context
	incoming <-chan []byte
	buf      bytes.Reader
	done     bool
}

func (i *input) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if i.buf.Len() == 0 {
		if i.done {
			return 0, io.EOF
		}
		if err := i.wire.send(9, nil); err != nil {
			return 0, err
		}
		select {
		case p := <-i.incoming:
			if p == nil {
				i.done = true
				return 0, io.EOF
			}
			i.buf.Reset(p)
		case <-i.ctx.Done():
			return 0, i.ctx.Err()
		}
	}
	return i.buf.Read(b)
}

func (s *Server) serve(c net.Conn) {
	defer c.Close()
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	w := &wire{c: c}
	var argv []string
	inv := Invocation{Env: make(map[string]string), Stdout: output{w, 2}, Stderr: output{w, 8}}
	var start []byte
	for start == nil {
		t, flags, b, e := w.read()
		if e != nil {
			return
		}
		switch t {
		case 10:
			argv = append(argv, string(b))
		case 11:
			k, v, ok := strings.Cut(string(b), "=")
			if ok {
				inv.Env[k] = v
			}
		case 1:
			start = b
		default:
			if flags&1 != 0 {
				return
			}
		}
	}
	le := binary.LittleEndian
	if len(argv) == 0 || len(start) < 20 || le.Uint16(start) < 1 {
		return
	}
	inv.Name, inv.Args = argv[0], argv[1:]
	s.mu.RLock()
	fn := s.handlers[inv.Name]
	s.mu.RUnlock()
	if fn == nil {
		_ = w.send(5, []byte("unknown host command"))
		return
	}
	inv.Dir = string(start[20:])
	inv.Rows, inv.Cols = le.Uint16(start[4:]), le.Uint16(start[6:])
	inv.PID, inv.UID, inv.GID = le.Uint32(start[8:]), le.Uint32(start[12:]), le.Uint32(start[16:])
	for n := range inv.TTY {
		inv.TTY[n] = le.Uint16(start[2:])&(1<<n) != 0
	}
	incoming := make(chan []byte, 1)
	inv.Stdin = &input{wire: w, ctx: ctx, incoming: incoming}
	go func() {
		defer cancel()
		for {
			t, flags, b, e := w.read()
			if e != nil {
				return
			}
			if t == 7 {
				b = nil
			} else if t != 2 {
				if flags&1 != 0 {
					return
				}
				continue
			}
			select {
			case incoming <- b:
			case <-ctx.Done():
				return
			}
		}
	}()
	code, err := fn(ctx, inv)
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(inv.Stderr, err)
		code = 1
	}
	_ = w.send(4, []byte{0, code})
}
