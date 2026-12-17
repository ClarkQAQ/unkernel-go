// Package tty speaks the guest kwtty protocol over vsock.
package tty

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"unkernel/internal/vsock"
)

type Options struct {
	DetachID        string
	DetachTimeout   time.Duration
	Path            string
	Args            []string
	Dir, User, Term string
	Env             map[string]string
	PTY             bool
	Rows, Cols      uint16
}

type Exit struct {
	ExitCode, Signal int
	CoreDumped       bool
}
type Result struct {
	Stdout, Stderr   []byte
	ExitCode, Signal int
}
type Session struct {
	ID   string `json:"id"`
	PID  uint32 `json:"pid"`
	PTS  uint32 `json:"pts"`
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

type Process struct {
	size           atomic.Uint32
	SessionID      string
	PTS            uint32
	Stdin          io.WriteCloser
	Stdout, Stderr io.ReadCloser
	PID            uint32
	conn           io.ReadWriteCloser
	sendMu         sync.Mutex
	out, errOut    *io.PipeWriter
	done           chan struct{}
	exit           Exit
	err            error
	stop           func() bool
}

var le = binary.LittleEndian
var sessionID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func openPayload(o Options) ([]byte, error) {
	if o.Path == "" && len(o.Args) > 0 {
		return nil, errors.New("kwtty: arguments require a program")
	}
	if o.Cols == 0 {
		o.Cols = 80
	}
	if o.Rows == 0 {
		o.Rows = 24
	}
	b := make([]byte, 10)
	le.PutUint16(b, 1)
	le.PutUint16(b[2:], o.Rows)
	le.PutUint16(b[4:], o.Cols)
	var err error
	add := func(tag byte, s string) {
		if err != nil {
			return
		}
		if strings.ContainsRune(s, '\x00') || len(b)+3+len(s) > 65535 {
			err = errors.New("kwtty: invalid or oversized session option")
			return
		}
		b = append(b, tag, byte(len(s)), byte(len(s)>>8))
		b = append(b, s...)
	}
	if o.PTY && o.Term == "" {
		o.Term = "xterm-256color"
	}
	if o.Term != "" {
		add(1, o.Term)
	}
	keys := make([]string, 0, len(o.Env))
	for k := range o.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if k == "" || strings.Contains(k, "=") {
			return nil, fmt.Errorf("kwtty: invalid environment name %q", k)
		}
		add(2, k+"="+o.Env[k])
	}
	if o.Path != "" {
		add(0x83, o.Path)
		for _, a := range o.Args {
			add(0x83, a)
		}
	}
	if o.Dir != "" {
		add(0x84, o.Dir)
	}
	if !o.PTY {
		add(0x85, "")
	}
	if o.User == "" || o.User == "root" || o.User == "0" {
		add(7, o.User)
	} else {
		add(0x87, o.User)
	}
	if o.DetachID != "" {
		if !o.PTY || !sessionID.MatchString(o.DetachID) || o.DetachTimeout < 0 || o.DetachTimeout.Milliseconds() > 1<<32-1 {
			return nil, errors.New("kwtty: invalid detachable terminal options")
		}
		value := le.AppendUint32(nil, uint32(o.DetachTimeout.Milliseconds()))
		value = append(value, o.DetachID...)
		b = append(b, 8, byte(len(value)), byte(len(value)>>8))
		b = append(b, value...)
	}
	if len(b) > 65535 {
		return nil, errors.New("kwtty: OPEN exceeds 65535 bytes")
	}
	return b, err
}

func writeFrame(w io.Writer, typ, flags byte, b []byte) error {
	if len(b) > 65535 {
		return errors.New("kwtty: frame too large")
	}
	msg := make([]byte, 4+len(b))
	msg[0], msg[1] = typ, flags
	le.PutUint16(msg[2:], uint16(len(b)))
	copy(msg[4:], b)
	n, err := w.Write(msg)
	if err == nil && n != len(msg) {
		return io.ErrShortWrite
	}
	return err
}

func readFrame(r io.Reader) (byte, byte, []byte, error) {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, 0, nil, err
	}
	b := make([]byte, le.Uint16(h[2:]))
	_, err := io.ReadFull(r, b)
	return h[0], h[1], b, err
}

func Spawn(ctx context.Context, h *vsock.Host, o Options) (*Process, error) {
	b, err := openPayload(o)
	if err != nil {
		return nil, err
	}
	return startProcess(ctx, h, o, b)
}

type opened struct{ features, pid, pts uint32 }

func open(ctx context.Context, h *vsock.Host, b []byte, features uint32) (*vsock.Conn, opened, error) {
	openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var err error
	var conn *vsock.Conn
	// The vsock driver is ready before kwtty listens. Retry quickly during boot.
	for delay := 5 * time.Millisecond; ; delay = min(delay+5*time.Millisecond, 100*time.Millisecond) {
		conn, err = h.Dial(openCtx, 1022)
		if err == nil {
			break
		}
		if !errors.Is(err, vsock.ErrRefused) {
			return nil, opened{}, err
		}
		select {
		case <-openCtx.Done():
			return nil, opened{}, openCtx.Err()
		case <-time.After(delay):
		}
	}
	stopOpen := context.AfterFunc(openCtx, func() { conn.Close() })
	var result opened
	if err = writeFrame(conn, 1, 0, b); err == nil {
		for {
			var typ, flags byte
			var msg []byte
			typ, flags, msg, err = readFrame(conn)
			if err != nil {
				break
			}
			if typ == 1 {
				if len(msg) < 14 || le.Uint16(msg) != 1 {
					err = errors.New("kwtty: invalid OPENED frame")
				} else {
					result = opened{le.Uint32(msg[2:]), le.Uint32(msg[6:]), le.Uint32(msg[10:])}
					if result.features&features != features {
						err = errors.New("kwtty: guest lacks requested session feature")
					}
				}
				break
			}
			if typ == 5 {
				err = fmt.Errorf("kwtty: %s", msg)
				break
			}
			if typ == 2 || typ == 4 || flags&1 != 0 {
				err = fmt.Errorf("kwtty: unexpected opening frame %d", typ)
				break
			}
		}
	}
	if !stopOpen() || err != nil {
		conn.Close()
		if openCtx.Err() != nil {
			return nil, opened{}, openCtx.Err()
		}
		return nil, opened{}, err
	}
	return conn, result, nil
}

func Attach(ctx context.Context, h *vsock.Host, id string, cols, rows uint16, replay bool) (*Process, error) {
	if !sessionID.MatchString(id) {
		return nil, errors.New("kwtty: invalid session ID")
	}
	o := Options{PTY: true, Cols: cols, Rows: rows, DetachID: id}
	b := make([]byte, 10)
	le.PutUint16(b, 1)
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}
	le.PutUint16(b[2:], rows)
	le.PutUint16(b[4:], cols)
	b = append(b, 0x89, byte(len(id)), 0)
	b = append(b, id...)
	if replay {
		b = append(b, 10, 0, 0)
	}
	return startProcess(ctx, h, o, b)
}

func ConnectGuest(ctx context.Context, h *vsock.Host, port uint16) (net.Conn, error) {
	if port == 0 {
		return nil, errors.New("kwtty: TCP port zero")
	}
	b := make([]byte, 10)
	le.PutUint16(b, 1)
	b = append(b, 0x86, 2, 0, byte(port), byte(port>>8))
	c, _, err := open(ctx, h, b, 2)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func startProcess(ctx context.Context, h *vsock.Host, o Options, b []byte) (*Process, error) {
	var required uint32
	if !o.PTY {
		required |= 1
	}
	if o.DetachID != "" {
		required |= 8
	}
	conn, opened, err := open(ctx, h, b, required)
	if err != nil {
		return nil, err
	}
	out, ow := io.Pipe()
	errOut, ew := io.Pipe()
	p := &Process{PID: opened.pid, PTS: opened.pts, SessionID: o.DetachID, conn: conn, Stdout: out, Stderr: errOut, out: ow, errOut: ew, done: make(chan struct{})}
	p.size.Store(uint32(le.Uint16(b[4:]))<<16 | uint32(le.Uint16(b[2:])))
	p.Stdin = &input{p: p}
	p.stop = context.AfterFunc(ctx, func() { p.Close() })
	go p.receive()
	return p, nil
}

func (p *Process) receive() {
	defer func() {
		p.stop()
		p.conn.Close()
		p.out.CloseWithError(p.err)
		p.errOut.CloseWithError(p.err)
		close(p.done)
	}()
	for {
		t, flags, b, err := readFrame(p.conn)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			p.err = err
			return
		}
		switch t {
		case 2, 8:
			w := p.out
			if t == 8 {
				w = p.errOut
			}
			if _, err = w.Write(b); err != nil && !errors.Is(err, io.ErrClosedPipe) {
				p.err = err
				return
			}
		case 4:
			if len(b) < 3 || b[0] > 1 {
				p.err = errors.New("kwtty: invalid exit frame")
				return
			}
			if b[0] == 0 {
				p.exit.ExitCode = int(b[1])
			} else {
				p.exit.Signal = int(b[1])
				p.exit.ExitCode = 128 + int(b[1])
				p.exit.CoreDumped = b[2] != 0
			}
			return
		case 5:
			p.err = fmt.Errorf("kwtty: %s", b)
			return
		case 1:
			p.err = errors.New("kwtty: duplicate open")
			return
		default:
			if flags&1 != 0 {
				p.err = fmt.Errorf("kwtty: unknown frame %d", t)
				return
			}
		}
	}
}
func (p *Process) send(t, f byte, b []byte) error {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	return writeFrame(p.conn, t, f, b)
}
func (p *Process) Session() (Session, bool) {
	size := p.size.Load()
	s := Session{ID: p.SessionID, PID: p.PID, PTS: p.PTS, Cols: uint16(size >> 16), Rows: uint16(size)}
	select {
	case <-p.done:
		return s, false
	default:
		return s, p.SessionID != ""
	}
}
func (p *Process) Wait() (Exit, error) { <-p.done; return p.exit, p.err }
func (p *Process) Resize(cols, rows uint16) error {
	var b [8]byte
	le.PutUint16(b[:], rows)
	le.PutUint16(b[2:], cols)
	if err := p.send(3, 0, b[:]); err != nil {
		return err
	}
	p.size.Store(uint32(cols)<<16 | uint32(rows))
	return nil
}
func (p *Process) Signal(name string) error {
	return p.send(6, 1, []byte(strings.TrimPrefix(name, "SIG")))
}
func (p *Process) Close() error { p.Stdout.Close(); p.Stderr.Close(); return p.conn.Close() }

type input struct {
	mu     sync.Mutex
	p      *Process
	closed bool
}

func (i *input) Write(b []byte) (int, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return 0, io.ErrClosedPipe
	}
	n := 0
	for n < len(b) {
		end := min(n+4096, len(b))
		if err := i.p.send(2, 0, b[n:end]); err != nil {
			return n, err
		}
		n = end
	}
	return n, nil
}
func (i *input) Close() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return nil
	}
	i.closed = true
	return i.p.send(7, 1, nil)
}

func Exec(ctx context.Context, h *vsock.Host, o Options, stdin []byte) (Result, error) {
	return exec(ctx, h, o, func(w io.Writer) error {
		_, _ = w.Write(stdin)
		return nil
	})
}

// ExecReader streams a driver archive without keeping its expanded bytes in memory.
func ExecReader(ctx context.Context, h *vsock.Host, o Options, stdin io.Reader) (Result, error) {
	return exec(ctx, h, o, func(w io.Writer) error {
		if stdin == nil {
			return nil
		}
		_, err := io.Copy(w, stdin)
		return err
	})
}

func exec(ctx context.Context, h *vsock.Host, o Options, input func(io.Writer) error) (Result, error) {
	o.PTY = false
	p, err := Spawn(ctx, h, o)
	if err != nil {
		return Result{}, err
	}
	defer p.Close()
	var stdout, stderr bytes.Buffer
	var wg sync.WaitGroup
	wg.Go(func() { io.Copy(&stdout, p.Stdout) })
	wg.Go(func() { io.Copy(&stderr, p.Stderr) })
	var inputErr error
	wg.Go(func() {
		inputErr = input(p.Stdin)
		p.Stdin.Close()
	})
	exit, err := p.Wait()
	wg.Wait()
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if err == nil && exit.ExitCode == 0 {
		err = inputErr
	}
	return Result{stdout.Bytes(), stderr.Bytes(), exit.ExitCode, exit.Signal}, err
}
