// Package virgl runs the upstream Wasm virglrenderer on a native offscreen GL context.
package virgl

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/tetratelabs/wazero/api"
)

type contextGL struct {
	symbol  func(string) uintptr
	close   func()
	desktop bool
}
type mapped struct {
	wasm   uint32
	native unsafe.Pointer
	length int
	write  bool
}
type driver struct {
	contextGL
	entries      map[string]reflect.Value
	strings      map[uint32]uint32
	syncs        map[uint32]uintptr
	nextSync     uint32
	maps         map[uint32]mapped
	pack, unpack uint32
}

func ptr[T any](p *T) uintptr { return uintptr(unsafe.Pointer(p)) }
func wasmCall(ctx context.Context, m api.Module, name string, a ...uint64) uint64 {
	r, e := m.ExportedFunction(name).Call(ctx, a...)
	if e != nil {
		panic(e)
	}
	if len(r) == 0 {
		return 0
	}
	return r[0]
}
func heapAlloc(ctx context.Context, m api.Module, n uint32) uint32 {
	p := uint32(wasmCall(ctx, m, "malloc", uint64(n)))
	if p == 0 && n != 0 {
		panic("renderer out of memory")
	}
	return p
}
func heap(m api.Module, p uint64, n uint64) []byte {
	if p > math.MaxUint32 || n > math.MaxUint32 {
		panic("renderer pointer overflow")
	}
	b, ok := m.Memory().Read(uint32(p), uint32(n))
	if !ok {
		panic("renderer pointer outside heap")
	}
	return b
}
func stringAt(m api.Module, p uint32) string {
	b := heap(m, uint64(p), uint64(m.Memory().Size()-p))
	i := bytes.IndexByte(b, 0)
	if i < 0 {
		panic("unterminated renderer string")
	}
	return string(b[:i])
}

var types = map[byte]reflect.Type{'p': reflect.TypeFor[uintptr](), 'a': reflect.TypeFor[uintptr](), 'h': reflect.TypeFor[uintptr](), 'u': reflect.TypeFor[uint32](), 'i': reflect.TypeFor[int32](), 'b': reflect.TypeFor[uint8](), 'f': reflect.TypeFor[float32](), 'd': reflect.TypeFor[float64](), 'q': reflect.TypeFor[uint64](), 'l': reflect.TypeFor[int]()}

func (g contextGL) validate() error {
	addr := g.symbol("glGetString")
	if addr == 0 {
		return fmt.Errorf("native GL is missing glGetString")
	}
	var version func(uint32) string
	purego.RegisterFunc(&version, addr)
	s := version(0x1f02)
	requiredMajor, requiredMinor := 3, 0
	if g.desktop {
		requiredMajor, requiredMinor = 4, 1
	} else {
		s = strings.TrimPrefix(s, "OpenGL ES ")
	}
	var major, minor int
	if _, e := fmt.Sscanf(s, "%d.%d", &major, &minor); e != nil || major < requiredMajor || major == requiredMajor && minor < requiredMinor {
		return fmt.Errorf("native GL %d.%d required; driver reported %q", requiredMajor, requiredMinor, s)
	}
	return nil
}
func bindGL(g contextGL) *driver {
	d := &driver{contextGL: g, entries: map[string]reflect.Value{}, strings: map[uint32]uint32{}, syncs: map[uint32]uintptr{}, maps: map[uint32]mapped{}}
	aliases := map[string]string{"glEnableIndexedEXT": "glEnablei", "glDisableIndexedEXT": "glDisablei", "glColorMaskIndexedEXT": "glColorMaski"}
	for name, layout := range entryLayout {
		p := g.symbol(name)
		if p == 0 {
			alt := aliases[name]
			if alt == "" {
				alt = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(name, "EXT"), "ARB"), "OES")
			}
			if alt != name {
				p = g.symbol(alt)
			}
		}
		if p == 0 {
			continue
		}
		in, out, _ := strings.Cut(layout, ">")
		ins := make([]reflect.Type, len(in))
		for i := range in {
			ins[i] = types[in[i]]
		}
		var outs []reflect.Type
		if len(out) > 0 {
			outs = []reflect.Type{types[out[0]]}
		}
		if name == "glMapBufferRange" {
			outs = []reflect.Type{reflect.TypeFor[unsafe.Pointer]()}
		}
		fn := reflect.New(reflect.FuncOf(ins, outs, false))
		purego.RegisterFunc(fn.Interface(), p)
		d.entries[name] = fn.Elem()
	}
	return d
}
func (d *driver) getString(ctx context.Context, m api.Module, name uint32) uint32 {
	if p := d.strings[name]; p != 0 {
		return p
	}
	var s string
	switch name {
	case 0x1f02:
		s = "OpenGL ES 3.0"
	case 0x8b8c:
		s = "OpenGL ES GLSL ES 3.00"
	case 0x1f03:
		s = "" // Expose the GLES 3 core operations implemented by this bridge.
	default:
		var get func(uint32) string
		purego.RegisterFunc(&get, d.symbol("glGetString"))
		s = get(name)
	}
	p := heapAlloc(ctx, m, uint32(len(s)+1))
	copy(heap(m, uint64(p), uint64(len(s)+1)), s+"\x00")
	d.strings[name] = p
	return p
}

var precision = regexp.MustCompile(`(?m)^\s*precision\s+(?:lowp|mediump|highp)\s+\w+\s*;`)
var version = regexp.MustCompile(`(?m)^\s*#version\s+\d+\s+es\b`)

func (d *driver) shaders(m api.Module, args []uint64) {
	n := uint32(args[1])
	table := heap(m, args[2], 4*uint64(n))
	var lengths []byte
	if args[3] != 0 {
		lengths = heap(m, args[3], 4*uint64(n))
	}
	var src strings.Builder
	for i := range n {
		p := binary.LittleEndian.Uint32(table[i*4:])
		if lengths != nil {
			l := int32(binary.LittleEndian.Uint32(lengths[i*4:]))
			if l >= 0 {
				src.Write(heap(m, uint64(p), uint64(l)))
				continue
			}
		}
		src.WriteString(stringAt(m, p))
	}
	s := src.String()
	if d.desktop {
		s = version.ReplaceAllString(s, "#version 410 core")
		s = precision.ReplaceAllString(s, "")
		s = strings.NewReplacer("highp ", "", "mediump ", "", "lowp ", "").Replace(s)
	}
	str := append([]byte(s), 0)
	bp := &str[0]
	var call func(uint32, int32, **byte, *int32)
	purego.RegisterFunc(&call, d.symbol("glShaderSource"))
	call(uint32(args[0]), 1, &bp, nil)
}
func (d *driver) invoke(ctx context.Context, m api.Module, name string, args []uint64) {
	name = strings.TrimPrefix(name, "kw_")
	switch name {
	case "glGetString":
		args[0] = uint64(d.getString(ctx, m, uint32(args[0])))
		return
	case "glShaderSource":
		d.shaders(m, args)
		return
	case "glGetFloatv", "glGetIntegerv":
		// Desktop core GL exposes the GLES aliased range as GL_POINT_SIZE_RANGE.
		if d.desktop && args[0] == 0x846d {
			args[0] = 0x0b12
		}
	case "glBindBuffer":
		switch args[0] {
		case 0x88eb:
			d.pack = uint32(args[1])
		case 0x88ec:
			d.unpack = uint32(args[1])
		}
	case "glUnmapBuffer":
		key := uint32(args[0])
		if v, ok := d.maps[key]; ok {
			if v.write {
				copy(unsafe.Slice((*byte)(v.native), v.length), heap(m, uint64(v.wasm), uint64(v.length)))
			}
			wasmCall(ctx, m, "free", uint64(v.wasm))
			delete(d.maps, key)
		}
	}
	fn, ok := d.entries[name]
	if !ok {
		switch name {
		case "glDepthRangef":
			if f := d.entries["glDepthRange"]; f.IsValid() {
				f.Call([]reflect.Value{reflect.ValueOf(float64(math.Float32frombits(uint32(args[0])))), reflect.ValueOf(float64(math.Float32frombits(uint32(args[1]))))})
				return
			}
		case "glClearDepthf":
			if f := d.entries["glClearDepth"]; f.IsValid() {
				f.Call([]reflect.Value{reflect.ValueOf(float64(math.Float32frombits(uint32(args[0]))))})
				return
			}
		}
		panic(fmt.Errorf("native GL does not provide %s", name))
	}
	layout, _, _ := strings.Cut(entryLayout[name], ">")
	inputs := make([]reflect.Value, len(layout))
	var ptrs []uintptr
	for i, c := range []byte(layout) {
		a := args[i]
		switch c {
		case 'f':
			inputs[i] = reflect.ValueOf(math.Float32frombits(uint32(a)))
		case 'd':
			inputs[i] = reflect.ValueOf(math.Float64frombits(a))
		case 'b':
			inputs[i] = reflect.ValueOf(uint8(a))
		case 'q':
			inputs[i] = reflect.ValueOf(a)
		case 'i':
			inputs[i] = reflect.ValueOf(int32(a))
		case 'u':
			inputs[i] = reflect.ValueOf(uint32(a))
		case 'l':
			inputs[i] = reflect.ValueOf(int(int32(a)))
		case 'h':
			inputs[i] = reflect.ValueOf(d.syncs[uint32(a)])
		case 'a':
			var p uintptr
			if n := uint32(args[1]); n != 0 {
				tab := heap(m, a, uint64(n)*4)
				ptrs = make([]uintptr, n)
				for j := range n {
					addr := binary.LittleEndian.Uint32(tab[j*4:])
					ptrs[j] = ptr(&heap(m, uint64(addr), 1)[0])
				}
				p = ptr(&ptrs[0])
			}
			inputs[i] = reflect.ValueOf(p)
		case 'p':
			p := uintptr(a)
			offset := strings.HasPrefix(name, "glDrawElements") || strings.HasPrefix(name, "glDrawRangeElements") || name == "glVertexAttribPointer" || name == "glVertexAttribIPointer" || name == "glReadPixels" && d.pack != 0 || (strings.Contains(name, "TexImage") || strings.Contains(name, "TexSubImage")) && d.unpack != 0
			if a != 0 && !offset {
				p = ptr(&heap(m, a, 1)[0])
			}
			inputs[i] = reflect.ValueOf(p)
		}
	}
	out := fn.Call(inputs)
	runtime.KeepAlive(ptrs)
	if name == "glDeleteSync" {
		delete(d.syncs, uint32(args[0]))
	}
	if len(out) == 0 {
		return
	}
	switch name {
	case "glMapBufferRange":
		mapPointer := out[0].UnsafePointer()
		if mapPointer == nil {
			args[0] = 0
			return
		}
		target, n, flags := uint32(args[0]), uint32(args[2]), uint32(args[3])
		a := heapAlloc(ctx, m, n)

		if flags&1 != 0 {
			copy(heap(m, uint64(a), uint64(n)), unsafe.Slice((*byte)(mapPointer), int(n)))
		}
		d.maps[target] = mapped{a, mapPointer, int(n), flags&2 != 0}
		args[0] = uint64(a)
	case "glFenceSync":
		p := uintptr(out[0].Uint())
		if p == 0 {
			args[0] = 0
			return
		}
		d.nextSync++
		d.syncs[d.nextSync] = p
		args[0] = uint64(d.nextSync)
	default:
		if out[0].Kind() == reflect.Int32 {
			args[0] = uint64(uint32(out[0].Int()))
		} else {
			args[0] = out[0].Uint()
		}
	}
}
