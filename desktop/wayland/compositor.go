// Package wayland presents the guest's wlandr surfaces and delivers window-system input.
package wayland

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"io"
	"math"
	"net"
	"sort"
	"sync"
	"time"

	"unkernel/assets"
	"unkernel/guest/shm"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

var le = binary.LittleEndian

const Port uint32 = 1023

type ID struct{ Conn, Surface uint32 }
type Role uint32

const (
	None Role = iota
	Toplevel
	Subsurface
	Cursor
	Popup
	DragIcon
)

type Surface struct {
	ID
	Role                                                 Role
	Title, AppID                                         string
	Root, Parent                                         uint32
	X, Y, Z, Width, Height, Scale, ViewWidth, ViewHeight int
	Generation                                           uint64
	GPU                                                  bool // the last frame came from a GPU buffer
}
type surface struct {
	Surface
	img    *image.RGBA
	damage image.Rectangle
}
type GPURef struct {
	External                                     bool
	ID, Modifier                                 uint64
	Width, Height, Format, Flags, Offset, Stride uint32
}
type Config struct {
	Width, Height int
	// GPUKind is a bitmask: 1 accepts virtgpu and 2 accepts external buffers.
	GPUKind    uint32
	ResolveGPU func(GPURef) image.Image
	// ReadGPU copies the damaged pixels into a compositor-owned buffer before ACK.
	ReadGPU func(GPURef, *image.RGBA, image.Rectangle) error
	Logf    func(string, ...any)
}
type Compositor struct {
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	listener net.Listener
	shared   *shm.Device
	cfg      Config
	engine   wazero.Runtime
	mod      api.Module
	exports  map[string]api.Function
	mu       sync.Mutex
	conn     net.Conn
	txErr    error
	surfaces map[ID]*surface
	handles  map[ID]*shm.File
	updates  chan struct{}
	start    time.Time
}

func Serve(ctx context.Context, l net.Listener, shared *shm.Device, cfg Config, source assets.Source) (*Compositor, error) {
	if l == nil {
		return nil, errors.New("Wayland needs a relay listener")
	}
	core, err := source.Read()
	if err != nil {
		return nil, fmt.Errorf("load Wayland compositor: %w", err)
	}
	if cfg.Width <= 0 {
		cfg.Width = 1024
	}
	if cfg.Height <= 0 {
		cfg.Height = 768
	}
	ctx, cancel := context.WithCancel(ctx)
	c := &Compositor{ctx: ctx, cancel: cancel, listener: l, shared: shared, cfg: cfg, done: make(chan struct{}), surfaces: map[ID]*surface{}, handles: map[ID]*shm.File{}, updates: make(chan struct{}, 1), start: time.Now()}
	c.engine = wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigCompiler().WithCloseOnContextDone(true))
	compiled, e := c.engine.CompileModule(ctx, core)
	if e != nil {
		cancel()
		c.engine.Close(context.Background())
		return nil, e
	}
	env := c.engine.NewHostModuleBuilder("env")
	for _, def := range compiled.ImportedFunctions() {
		_, name, _ := def.Import()
		env.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, m api.Module, a []uint64) { c.callback(name, m, a) }), def.ParamTypes(), def.ResultTypes()).Export(name)
	}
	if _, e = env.Instantiate(ctx); e == nil {
		c.mod, e = c.engine.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName("wland"))
	}
	if e != nil {
		cancel()
		c.engine.Close(context.Background())
		return nil, e
	}
	c.exports = make(map[string]api.Function)
	go c.serve()
	return c, nil
}
func (c *Compositor) serve() {
	defer close(c.done)
	defer c.engine.Close(context.Background())
	defer c.cancel()
	stop := context.AfterFunc(c.ctx, func() { c.listener.Close() })
	defer stop()
	ticker := time.NewTicker(time.Second / 60)
	defer ticker.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, e := c.listener.Accept()
		if e != nil {
			c.cancel()
			return
		}
		c.mu.Lock()
		if c.conn != nil {
			c.mu.Unlock()
			conn.Close()
			continue
		}
		c.conn = conn
		c.txErr = nil
		_, e = c.call("init", 1, 120, 1)
		if e == nil {
			_, e = c.call("desktop_size", uint64(c.cfg.Width), uint64(c.cfg.Height))
		}
		gpu := c.cfg.GPUKind
		if c.cfg.ResolveGPU == nil && c.cfg.ReadGPU == nil {
			gpu = 0
		}
		if e == nil {
			_, e = c.call("set_gpu_source", uint64(gpu))
		}
		c.mu.Unlock()
		if e != nil {
			conn.Close()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer conn.Close()
			end := make(chan struct{})
			stopConn := context.AfterFunc(c.ctx, func() { conn.Close() })
			defer stopConn()
			go func() {
				defer close(end)
				var hdr [4]byte
				for {
					if _, err := io.ReadFull(conn, hdr[:]); err != nil {
						return
					}
					n := le.Uint32(hdr[:])
					if n == 0 || n > 256<<20 {
						return
					}
					p := make([]byte, n)
					if _, err := io.ReadFull(conn, p); err != nil {
						return
					}
					c.mu.Lock()
					err := c.message(p)
					c.mu.Unlock()
					if err != nil {
						c.log("wland relay: %v", err)
						return
					}
				}
			}()
			for {
				select {
				case <-end:
					c.mu.Lock()
					c.conn = nil
					clear(c.handles)
					clear(c.surfaces)
					c.signal()
					c.mu.Unlock()
					return
				case <-ticker.C:
					c.mu.Lock()
					_, err := c.call("tick", uint64(c.millis()), 0, 16666667, 1)
					c.mu.Unlock()
					if err != nil {
						conn.Close()
					}
				}
			}
		}()
	}
}
func (c *Compositor) log(f string, a ...any) {
	if c.cfg.Logf != nil {
		c.cfg.Logf(f, a...)
	}
}
func (c *Compositor) Close() error             { c.cancel(); <-c.done; return nil }
func (c *Compositor) Updates() <-chan struct{} { return c.updates }
func (c *Compositor) Done() <-chan struct{}    { return c.done }
func (c *Compositor) signal() {
	select {
	case c.updates <- struct{}{}:
	default:
	}
}
func (c *Compositor) Surfaces() []Surface {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Surface
	for _, s := range c.surfaces {
		out = append(out, s.Surface)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Conn != out[j].Conn {
			return out[i].Conn < out[j].Conn
		}
		return out[i].Surface < out[j].Surface
	})
	return out
}
func (c *Compositor) Frame(id ID) *image.RGBA {
	img, _ := c.FrameSince(id, 0)
	return img
}

// FrameSince returns an independent copy of the pixels changed since generation.
// The rectangle is in surface coordinates. Missing a commit requires a full
// refresh. A nil image means no work, and generation zero means no surface.
func (c *Compositor) FrameSince(id ID, generation uint64) (*image.RGBA, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.surfaces[id]
	if s == nil || s.img == nil {
		return nil, 0
	}
	rect := s.img.Rect
	if generation != 0 {
		if generation == s.Generation {
			return nil, generation
		}
		if generation+1 == s.Generation {
			rect = s.damage
			if rect.Empty() {
				return nil, s.Generation
			}
		}
	}
	img := image.NewRGBA(rect)
	draw.Draw(img, rect, s.img, rect.Min, draw.Src)
	return img, s.Generation
}
func (c *Compositor) get(id ID) *surface {
	s := c.surfaces[id]
	if s == nil {
		s = &surface{Surface: Surface{ID: id}}
		c.surfaces[id] = s
	}
	return s
}
func (c *Compositor) millis() uint32 { return uint32(time.Since(c.start) / time.Millisecond) }
func (c *Compositor) call(name string, args ...uint64) (uint32, error) {
	if c.conn == nil {
		return 0, net.ErrClosed
	}
	// Callers hold mu. Reuse each export's Wasm stack across frames.
	f := c.exports[name]
	if f == nil {
		f = c.mod.ExportedFunction("wland_" + name)
		if f == nil {
			return 0, fmt.Errorf("missing wland_%s export", name)
		}
		c.exports[name] = f
	}
	r, e := f.Call(c.ctx, args...)
	if e != nil {
		return 0, e
	}
	if c.txErr != nil {
		return 0, c.txErr
	}
	if len(r) > 0 {
		return uint32(r[0]), nil
	}
	return 0, nil
}
func (c *Compositor) callback(name string, m api.Module, a []uint64) {
	word := func(i int) uint32 { return uint32(a[i]) }
	id := func() ID { return ID{word(0), word(1)} }
	data := func(i int) []byte { b, _ := m.Memory().Read(word(i), word(i+1)); return b }
	switch name {
	case "js_send":
		p := data(0)
		hdr := le.AppendUint32(nil, uint32(len(p)))
		bufs := net.Buffers{hdr, p}
		_, c.txErr = bufs.WriteTo(c.conn)
	case "js_log":
		c.log("wland: %s", data(0))
	case "js_surface_event":
		if word(2) == math.MaxUint32 {
			delete(c.surfaces, id())
		} else {
			c.get(id()).Role = Role(word(2))
		}
		c.signal()
	case "js_set_title":
		c.get(id()).Title = string(data(2))
		c.signal()
	case "js_set_app_id":
		c.get(id()).AppID = string(data(2))
		c.signal()
	case "js_conn_close":
		for key := range c.surfaces {
			if key.Conn == word(0) {
				delete(c.surfaces, key)
			}
		}
		for key := range c.handles {
			if key.Conn == word(0) {
				delete(c.handles, key)
			}
		}
		c.signal()
	case "js_handle_open":
		if word(2) == 1 && c.shared != nil {
			f, e := c.shared.OpenID(word(3))
			if e == nil {
				c.handles[id()] = f
			} else {
				c.log("open kwshm %d: %v", word(3), e)
			}
		}
	case "js_handle_close":
		delete(c.handles, id())
	}
}
func (c *Compositor) input(name string, args ...uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, e := c.call(name, args...)
	return e
}
func b32(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}
func u32(v int) uint64       { return uint64(uint32(v)) }
func fixed(v float64) uint64 { return uint64(uint32(int32(math.Round(v * 256)))) }
func (c *Compositor) Focus(id ID) error {
	return c.input("keyboard_enter", uint64(id.Conn), uint64(id.Surface))
}
func (c *Compositor) Blur(id ID) error { return c.input("keyboard_leave", uint64(id.Conn)) }
func (c *Compositor) Key(id ID, key uint32, pressed bool) error {
	return c.input("key", uint64(id.Conn), uint64(c.millis()), uint64(key), b32(pressed))
}
func (c *Compositor) PointerEnter(id ID, x, y float64) error {
	return c.input("pointer_enter", uint64(id.Conn), uint64(id.Surface), fixed(x), fixed(y))
}
func (c *Compositor) PointerLeave(id ID) error { return c.input("pointer_leave", uint64(id.Conn)) }
func (c *Compositor) Pointer(id ID, x, y, dx, dy float64) error {
	return c.input("pointer_motion", uint64(id.Conn), uint64(c.millis()), fixed(x), fixed(y), fixed(dx), fixed(dy), fixed(dx), fixed(dy), math.Float64bits(float64(time.Since(c.start).Microseconds())))
}
func (c *Compositor) Button(id ID, button uint32, pressed bool) error {
	return c.input("pointer_button", uint64(id.Conn), uint64(c.millis()), uint64(button), b32(pressed))
}
func (c *Compositor) Scroll(id ID, axis uint32, value float64, value120 int) error {
	return c.input("pointer_axis", uint64(id.Conn), uint64(c.millis()), uint64(axis), fixed(value), u32(value120))
}
func (c *Compositor) Resize(id ID, w, h int) error {
	return c.input("request_resize", uint64(id.Conn), uint64(id.Surface), u32(w), u32(h), 0)
}
func (c *Compositor) CloseWindow(id ID) error {
	return c.input("close", uint64(id.Conn), uint64(id.Surface))
}
func (c *Compositor) SetDesktop(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("invalid desktop size %dx%d", w, h)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg.Width, c.cfg.Height = w, h
	if c.conn == nil {
		return nil
	}
	_, e := c.call("desktop_size", u32(w), u32(h))
	return e
}
