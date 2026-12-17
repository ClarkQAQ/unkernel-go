package virgl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"unkernel/assets"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

type Renderer struct {
	jobs chan job
	stop chan struct{}
	done chan struct{}
	once sync.Once
}
type glLog struct{}

func (glLog) Write(p []byte) (int, error) {
	slog.Debug("virglrenderer", "message", strings.TrimSpace(string(p)))
	return len(p), nil
}

type session struct {
	m api.Module
	d *driver
}
type job struct {
	fn   func(*session) error
	done chan error
}

// New opens a native graphics context and initializes the pinned virglrenderer.
func New(ctx context.Context, source assets.Source) (*Renderer, error) {
	return NewWithCache(ctx, source, "")
}

// NewWithCache shares compiled VirGL code across boots, keeping each GL context private.
func NewWithCache(ctx context.Context, source assets.Source, cacheDir string) (*Renderer, error) {
	wasm, err := source.Read()
	if err != nil {
		return nil, fmt.Errorf("load virgl renderer: %w", err)
	}
	r := &Renderer{jobs: make(chan job), stop: make(chan struct{}), done: make(chan struct{})}
	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(r.done)
		defer func() {
			if v := recover(); v != nil {
				select {
				case ready <- fmt.Errorf("initialize native virgl: %v", v):
				default:
				}
			}
		}()
		g, e := openGL()
		if e != nil {
			ready <- e
			return
		}
		defer g.close()
		if e = g.validate(); e != nil {
			ready <- e
			return
		}
		config := wazero.NewRuntimeConfig()
		if cacheDir != "" {
			cache, err := wazero.NewCompilationCacheWithDir(filepath.Join(cacheDir, runtime.Version()))
			if err != nil {
				ready <- err
				return
			}
			defer cache.Close(context.Background())
			config = config.WithCompilationCache(cache)
		}
		wr := wazero.NewRuntimeWithConfig(context.Background(), config)
		defer wr.Close(context.Background())
		s, e := initialize(ctx, wr, g, wasm)
		ready <- e
		if e != nil {
			return
		}
		for {
			select {
			case <-r.stop:
				return
			case j := <-r.jobs:
				func() {
					defer func() {
						if v := recover(); v != nil {
							j.done <- fmt.Errorf("virgl: %v", v)
						}
					}()
					j.done <- j.fn(s)
				}()
			}
		}
	}()
	if err := <-ready; err != nil {
		return nil, err
	}
	return r, nil
}
func (r *Renderer) Close() error { r.once.Do(func() { close(r.stop) }); <-r.done; return nil }
func (r *Renderer) run(ctx context.Context, f func(*session) error) error {
	j := job{f, make(chan error, 1)}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.done:
		return errors.New("renderer closed")
	case r.jobs <- j:
	}
	// The operation owns the caller's buffers until its GL calls complete.
	return <-j.done
}
func initialize(ctx context.Context, rt wazero.Runtime, g contextGL, wasm []byte) (*session, error) {
	cm, e := rt.CompileModule(ctx, wasm)
	if e != nil {
		return nil, e
	}
	defer cm.Close(ctx)
	// Inline vtest uses open("/dev/null") only for the decoder's placeholder
	// file descriptors. Its shared data lives inside the renderer heap.
	var nextFD uint32 = 3
	nullFDs := map[uint32]bool{}
	wasi := rt.NewHostModuleBuilder("wasi_snapshot_preview1")
	wasi_snapshot_preview1.NewFunctionExporter().ExportFunctions(wasi)
	wasi.NewFunctionBuilder().WithFunc(func(fd uint32) uint32 {
		if !nullFDs[fd] {
			return 8
		}
		delete(nullFDs, fd)
		return 0
	}).Export("fd_close")
	if _, e = wasi.Instantiate(ctx); e != nil {
		return nil, e
	}
	d := bindGL(g)
	env := rt.NewHostModuleBuilder("env")
	start := time.Now()
	for _, def := range cm.ImportedFunctions() {
		mod, name, _ := def.Import()
		if mod != "env" {
			continue
		}
		callback := func(ctx context.Context, m api.Module, a []uint64) {
			switch name {
			case "emscripten_webgl_make_context_current":
				a[0] = 0
			case "emscripten_webgl_get_current_context":
				a[0] = 1
			case "emscripten_get_now":
				a[0] = math.Float64bits(float64(time.Since(start)) / float64(time.Millisecond))
			case "emscripten_resize_heap":
				want := (a[0] + 65535) >> 16
				cur, _ := m.Memory().Grow(0)
				if want <= uint64(cur) {
					a[0] = 1
					return
				}
				_, ok := m.Memory().Grow(uint32(want) - cur)
				a[0] = 0
				if ok {
					a[0] = 1
				}
			case "__assert_fail":
				panic(fmt.Sprintf("renderer assertion %s at %s:%d", stringAt(m, uint32(a[0])), stringAt(m, uint32(a[1])), a[2]))
			case "_abort_js", "__call_sighandler":
				panic("renderer aborted")
			case "_emscripten_runtime_keepalive_clear":
				return
			case "__syscall_openat":
				if stringAt(m, uint32(a[1])) == "/dev/null" {
					a[0] = uint64(nextFD)
					nullFDs[nextFD] = true
					nextFD++
					return
				}
				a[0] = math.MaxUint32 - 1
			case "__syscall_fcntl64", "__syscall_ioctl", "__syscall_poll":
				a[0] = uint64(math.MaxUint32 - 37)
			default:
				if strings.HasPrefix(name, "gl") || strings.HasPrefix(name, "kw_gl") {
					d.invoke(ctx, m, name, a)
					return
				}
				panic("unknown renderer import: " + name)
			}
		}
		env.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(callback), def.ParamTypes(), def.ResultTypes()).Export(name)
	}
	if _, e = env.Instantiate(ctx); e != nil {
		return nil, e
	}
	m, e := rt.InstantiateModule(ctx, cm, wazero.NewModuleConfig().WithStderr(glLog{}).WithStartFunctions("__wasm_call_ctors").WithSysWalltime().WithSysNanotime())
	if e != nil {
		return nil, e
	}
	val, e := m.ExportedFunction("kw_virgl_init").Call(ctx, 1)
	if e != nil {
		return nil, e
	}
	if int32(val[0]) != 0 {
		return nil, fmt.Errorf("initialize virgl: %d", int32(val[0]))
	}
	return &session{m, d}, nil
}
func (r *Renderer) Capset(ctx context.Context, id uint32) (data []byte, version uint32, err error) {
	err = r.run(ctx, func(s *session) error {
		const maxSize = 1408
		p := heapAlloc(ctx, s.m, maxSize+4)
		defer wasmCall(ctx, s.m, "free", uint64(p))
		n := int32(wasmCall(ctx, s.m, "kw_vgpu_capset", uint64(id), uint64(p), maxSize, uint64(p+maxSize)))
		if n <= 0 || n > maxSize {
			return fmt.Errorf("virgl capset %d: %d", id, n)
		}
		version, _ = s.m.Memory().ReadUint32Le(p + maxSize)
		data = bytes.Clone(heap(s.m, uint64(p), uint64(n)))
		return nil
	})
	return
}
func (r *Renderer) Name(ctx context.Context) (name string, err error) {
	err = r.run(ctx, func(s *session) error { name = stringAt(s.m, s.d.getString(ctx, s.m, 0x1f01)); return nil })
	return
}
