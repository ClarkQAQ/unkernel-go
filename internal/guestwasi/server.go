// Package guestwasi runs wasm32-wasi commands handed to the host by kwwasi.
// File, directory and socket calls use the guest process's own descriptors.
package guestwasi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/sys"
	"unkernel/internal/kernel"
	"unkernel/internal/vsock"
)

var le = binary.LittleEndian

const maxFrame = 64 << 20

type Server struct {
	programs map[[16]byte]*program
	listener *vsock.Listener
	cache    wazero.CompilationCache
	mu       sync.Mutex
	ids      map[string][32]byte
	modules  map[[32]byte][]byte
	conns    map[*vsock.Conn]struct{}
	wg       sync.WaitGroup
	closed   bool
}

func Serve(h *vsock.Host) (*Server, error) {
	l, err := h.Listen(1021)
	if err != nil {
		return nil, err
	}
	s := &Server{programs: make(map[[16]byte]*program), listener: l, cache: wazero.NewCompilationCache(), ids: make(map[string][32]byte), modules: make(map[[32]byte][]byte), conns: make(map[*vsock.Conn]struct{})}
	s.wg.Go(s.serve)
	return s, nil
}
func (s *Server) serve() {
	for {
		c, err := s.listener.AcceptConn()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			c.Close()
			return
		}
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		s.wg.Go(func() {
			defer func() { c.Close(); s.mu.Lock(); delete(s.conns, c); s.mu.Unlock() }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			code, err := s.execute(ctx, c, cancel)
			if errors.Is(err, threadReturned) {
				c.CloseWrite()
				return
			}
			msg := ""
			if err != nil {
				msg = "kwwasi: " + err.Error()
			}
			writeFrame(c, 3, append(le.AppendUint32(nil, code), msg...))
			c.CloseWrite()
		})
	}
}
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.listener.Close()
	for c := range s.conns {
		c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
	return s.cache.Close(context.Background())
}

func readFrame(r io.Reader) (uint32, []byte, error) {
	var header [8]byte
	if _, e := io.ReadFull(r, header[:]); e != nil {
		return 0, nil, e
	}
	n := le.Uint32(header[4:])
	if n > maxFrame {
		return 0, nil, errors.New("oversized kwwasi frame")
	}
	b := make([]byte, n)
	_, e := io.ReadFull(r, b)
	return le.Uint32(header[:]), b, e
}
func writeFrame(w io.Writer, op uint32, b []byte) error {
	p := make([]byte, 8+len(b))
	le.PutUint32(p, op)
	le.PutUint32(p[4:], uint32(len(b)))
	copy(p[8:], b)
	_, e := w.Write(p)
	return e
}

type guest struct {
	conn                *vsock.Conn
	args, env           [][]byte
	preopen             map[uint32][]byte
	base                time.Time
	realtime, monotonic uint64
	replies             chan []byte
	ctx                 context.Context
}

func (g *guest) parse(b []byte) (identity []byte, settled bool, err error) {
	if len(b) < 80 || le.Uint32(b) != 3 {
		return nil, false, errors.New("invalid kwwasi START")
	}
	argc, envc, npre := le.Uint32(b[4:]), le.Uint32(b[8:]), le.Uint32(b[12:])
	identity = b[16:56]
	settled = le.Uint64(b[56:])&1 == 0
	g.realtime, g.monotonic = le.Uint64(b[64:]), le.Uint64(b[72:])
	b = b[80:]
	str := func() ([]byte, bool) {
		if len(b) < 4 {
			return nil, false
		}
		n := le.Uint32(b)
		b = b[4:]
		if uint64(n) > uint64(len(b)) {
			return nil, false
		}
		s := b[:n]
		b = b[n:]
		return s, true
	}
	for range argc {
		v, ok := str()
		if !ok {
			return nil, false, io.ErrUnexpectedEOF
		}
		g.args = append(g.args, v)
	}
	for range envc {
		v, ok := str()
		if !ok {
			return nil, false, io.ErrUnexpectedEOF
		}
		g.env = append(g.env, v)
	}
	for range npre {
		if len(b) < 4 {
			return nil, false, io.ErrUnexpectedEOF
		}
		fd := le.Uint32(b)
		b = b[4:]
		v, ok := str()
		if !ok {
			return nil, false, io.ErrUnexpectedEOF
		}
		g.preopen[fd] = v
	}
	if len(b) > 0 {
		return nil, false, errors.New("trailing bytes in kwwasi START")
	}
	return
}
func (s *Server) module(c *vsock.Conn, id []byte, settled bool, token [16]byte) ([]byte, error) {
	size := le.Uint64(id)
	if size > 1<<30 {
		return nil, errors.New("WASI program exceeds 1 GiB")
	}
	name := string(id)
	s.mu.Lock()
	digest, ok := s.ids[name]
	var body []byte
	if ok && settled {
		body = s.modules[digest]
	}
	s.mu.Unlock()
	msg := make([]byte, 20)
	copy(msg[4:], token[:])
	if body == nil {
		le.PutUint32(msg, 1)
	}
	if err := writeFrame(c, 4, msg); err != nil {
		return nil, err
	}
	if body != nil {
		return body, nil
	}
	for uint64(len(body)) < size {
		op, ch, e := readFrame(c)
		if e != nil {
			return nil, e
		}
		if op != 5 || len(ch) == 0 || len(ch) > 256<<10 || uint64(len(body)+len(ch)) > size {
			return nil, errors.New("invalid WASI module DATA")
		}
		body = append(body, ch...)
	}
	op, tail, err := readFrame(c)
	if err != nil {
		return nil, err
	}
	if op != 6 || len(tail) != 48 {
		return nil, errors.New("missing WASI module END")
	}
	if settled && bytes.Equal(id, tail[:40]) {
		sum := sha256.Sum256(body)
		s.mu.Lock()
		if len(s.ids) >= 128 {
			clear(s.ids)
			clear(s.modules)
		}
		s.ids[name] = sum
		s.modules[sum] = body
		s.mu.Unlock()
	}
	return body, nil
}
func (s *Server) execute(ctx context.Context, c *vsock.Conn, cancel context.CancelFunc) (uint32, error) {
	op, in, err := readFrame(c)
	if err != nil {
		return 126, err
	}
	if op == 7 {
		return s.thread(ctx, c, cancel, in)
	}
	if op != 1 {
		return 126, errors.New("expected a WASI START frame")
	}
	g := &guest{conn: c, ctx: ctx, preopen: make(map[uint32][]byte), base: time.Now(), replies: make(chan []byte)}
	id, settled, err := g.parse(in)
	if err != nil {
		return 126, err
	}
	var token [16]byte
	rand.Read(token[:])
	body, err := s.module(c, id, settled, token)
	if err != nil {
		return 126, err
	}
	g.readReplies(cancel)
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithCoreFeatures(api.CoreFeaturesV2|experimental.CoreFeaturesThreads|experimental.CoreFeaturesTailCall|experimental.CoreFeaturesExtendedConst).WithCompilationCache(s.cache).WithCloseOnContextDone(true))
	defer rt.Close(context.Background())
	m, err := rt.CompileModule(ctx, body)
	if err != nil {
		return 126, err
	}
	defer m.Close(ctx)
	shared := false
	if len(m.ImportedMemories()) > 0 {
		if len(m.ImportedMemories()) != 1 {
			return 126, errors.New("WASI requires one memory")
		}
		d := m.ImportedMemories()[0]
		ns, name, _ := d.Import()
		if ns != "env" || name != "memory" {
			return 126, errors.New("unsupported WASI memory import")
		}
		var fixed []byte
		fixed, shared, err = kernel.PrepareProgramMemory(body)
		if err != nil {
			return 126, err
		}
		if shared {
			m, err = rt.CompileModule(ctx, fixed)
			if err != nil {
				return 126, err
			}
			defer m.Close(ctx)
		}
		max, hasMax := d.Max()
		_, err = rt.InstantiateWithConfig(ctx, memoryProvider(d.Min(), max, hasMax, shared), wazero.NewModuleConfig().WithName("env"))
		if err != nil {
			return 126, err
		}
	}
	bs := map[string]wazero.HostModuleBuilder{}
	seen := map[[2]string]bool{}
	for _, def := range m.ImportedFunctions() {
		ns, name, _ := def.Import()
		if ns != "wasi_snapshot_preview1" && ns != "wasi_unstable" && !(ns == "wasi" && name == "thread-spawn" && shared) {
			return 126, fmt.Errorf("unsupported import %s.%s", ns, name)
		}
		k := [2]string{ns, name}
		if seen[k] {
			continue
		}
		seen[k] = true
		b := bs[ns]
		if b == nil {
			b = rt.NewHostModuleBuilder(ns)
			bs[ns] = b
		}
		b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
			link := ctx.Value(guestKey{}).(*guest)
			link.call(ctx, mod, name, ns == "wasi_unstable", stack)
		}), def.ParamTypes(), def.ResultTypes()).Export(name)
	}
	for _, b := range bs {
		if _, e := b.Instantiate(ctx); e != nil {
			return 126, e
		}
	}
	p := &program{rt: rt, module: m, parent: ctx, args: g.args, env: g.env, preopen: maps.Clone(g.preopen), real: g.realtime, mono: g.monotonic, base: g.base}
	s.mu.Lock()
	s.programs[token] = p
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.programs, token); s.mu.Unlock(); cancel(); p.parts.Wait() }()
	return p.run(g, "_start")
}

type guestKey struct{}
type program struct {
	rt         wazero.Runtime
	module     wazero.CompiledModule
	parent     context.Context
	parts      sync.WaitGroup
	args, env  [][]byte
	preopen    map[uint32][]byte
	real, mono uint64
	base       time.Time
}

var threadReturned = errors.New("WASI thread returned")

func (s *Server) thread(ctx context.Context, c *vsock.Conn, cancel context.CancelFunc, in []byte) (uint32, error) {
	if len(in) != 28 || le.Uint32(in) != 3 {
		return 126, errors.New("invalid WASI thread")
	}
	token := [16]byte(in[4:])
	s.mu.Lock()
	p := s.programs[token]
	if p != nil {
		p.parts.Add(1)
	}
	s.mu.Unlock()
	if p == nil {
		return 126, errors.New("WASI process no longer running")
	}
	defer p.parts.Done()
	stop := context.AfterFunc(p.parent, func() { cancel(); c.Close() })
	defer stop()
	g := &guest{ctx: ctx, conn: c, replies: make(chan []byte), preopen: maps.Clone(p.preopen), args: p.args, env: p.env, base: p.base, realtime: p.real, monotonic: p.mono}
	g.readReplies(cancel)
	return p.run(g, "wasi_thread_start", uint64(le.Uint32(in[20:])), uint64(le.Uint32(in[24:])))
}
func (g *guest) readReplies(cancel context.CancelFunc) {
	ctx, c := g.ctx, g.conn
	go func() {
		defer cancel()
		for {
			op, b, e := readFrame(c)
			if e != nil || op != 2 || len(b) < 4 {
				return
			}
			select {
			case g.replies <- b:
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (p *program) run(g *guest, entry string, args ...uint64) (uint32, error) {
	ctx := context.WithValue(g.ctx, guestKey{}, g)
	prog, err := p.rt.InstantiateModule(ctx, p.module, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		return 126, err
	}
	defer prog.Close(context.Background())
	start := prog.ExportedFunction(entry)
	if start == nil {
		return 126, fmt.Errorf("no %s export", entry)
	}
	_, err = start.Call(ctx, args...)
	if entry == "wasi_thread_start" && err == nil {
		return 0, threadReturned
	}
	var exit *sys.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return 128, err
	}
	return 0, nil
}

func memoryProvider(min, max uint32, hasMax, shared bool) []byte {
	flags := byte(0)
	if hasMax {
		flags = 1
	}
	if shared {
		flags |= 2
	}
	desc := binary.AppendUvarint([]byte{1, flags}, uint64(min))
	if hasMax {
		desc = binary.AppendUvarint(desc, uint64(max))
	}
	b := []byte{0, 97, 115, 109, 1, 0, 0, 0, 5, byte(len(desc))}
	b = append(b, desc...)
	return append(b, 7, 10, 1, 6, 'm', 'e', 'm', 'o', 'r', 'y', 2, 0)
}
