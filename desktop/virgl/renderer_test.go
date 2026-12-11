package virgl

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image/color"
	"os"
	"testing"

	"github.com/ebitengine/purego"

	"unkernel/desktop/wayland"
	"unkernel/internal/testassets"
)

func TestNativeVirgl(t *testing.T) {
	if os.Getenv("UNKERNEL_GPU_HARDWARE") != "1" {
		t.Skip("set UNKERNEL_GPU_HARDWARE=1 for a native GPU")
	}
	r, e := New(t.Context(), testassets.Bundle(t).Virgl)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	name, e := r.Name(t.Context())
	if name == "" || e != nil {
		t.Fatalf("renderer %q: %v", name, e)
	}
	for id, n := range map[uint32]int{1: 308, 2: 1408} {
		b, v, e := r.Capset(t.Context(), id)
		if e != nil || len(b) != n || v != id {
			t.Fatalf("capset %d: version=%d, bytes=%d, %v", id, v, len(b), e)
		}
	}
	t.Log(name)
	submit := func(op, context uint32, words []uint32, payload []byte) {
		t.Helper()
		cmd := make([]byte, 24+4*len(words))
		binary.LittleEndian.PutUint32(cmd, op)
		binary.LittleEndian.PutUint32(cmd[16:], context)
		for i, w := range words {
			binary.LittleEndian.PutUint32(cmd[24+i*4:], w)
		}
		code, err := r.Command(t.Context(), cmd, payload)
		if code != 0 || err != nil {
			t.Fatalf("command %#x -> %#x: %v", op, code, err)
		}
	}
	submit(0x200, 1, make([]uint32, 18), nil)
	submit(0x204, 1, []uint32{77, 2, 2, 10, 4, 4, 1, 1, 0, 0, 0}, nil)
	submit(0x202, 1, []uint32{77}, nil)
	tx := []uint32{0, 0, 0, 4, 4, 1, 0, 0, 77, 0, 16, 64}
	pixels := make([]byte, 64)
	for i := range pixels {
		pixels[i] = byte(i * 7)
		if i%4 == 3 {
			pixels[i] = 255
		}
	}
	submit(0x205, 1, tx, pixels)
	got := make([]byte, len(pixels))
	submit(0x206, 1, tx, got)
	if !bytes.Equal(got, pixels) {
		t.Fatalf("GPU readback %x, want %x", got, pixels)
	}
	// A cropped, vertically inverted XRGB DMA-BUF on padded 16-byte rows.
	frame := r.WaylandFrame(wayland.GPURef{ID: 77, Width: 2, Height: 2, Format: 0x34325258, Offset: 20, Stride: 16, Flags: 1})
	if frame == nil {
		t.Fatal("missing Wayland frame")
	}
	for y := range 2 {
		for x := range 2 {
			at := (2-y)*16 + (x+1)*4
			want := color.RGBA{pixels[at+2], pixels[at+1], pixels[at], 255}
			if got := frame.At(x, y); got != want {
				t.Fatalf("Wayland pixel (%d,%d) = %v, want %v", x, y, got, want)
			}
		}
	}
}

func TestNativeShaderTranslation(t *testing.T) {
	if os.Getenv("UNKERNEL_GPU_HARDWARE") != "1" {
		t.Skip("set UNKERNEL_GPU_HARDWARE=1 for a native GPU")
	}
	ctx := t.Context()
	r, e := New(ctx, testassets.Bundle(t).Virgl)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	e = r.run(ctx, func(s *session) error {
		var create func(uint32) uint32
		var compile, release func(uint32)
		var status func(uint32, uint32, *int32)
		var log func(uint32, int32, *int32, *byte)
		purego.RegisterFunc(&create, s.d.symbol("glCreateShader"))
		purego.RegisterFunc(&compile, s.d.symbol("glCompileShader"))
		purego.RegisterFunc(&status, s.d.symbol("glGetShaderiv"))
		purego.RegisterFunc(&release, s.d.symbol("glDeleteShader"))
		purego.RegisterFunc(&log, s.d.symbol("glGetShaderInfoLog"))
		src := "#version 300 es\nprecision highp float;\nout vec4 frag; void main(){frag=vec4(1.0,0.0,0.0,1.0);}\n"
		p := heapAlloc(ctx, s.m, uint32(len(src)+5))
		defer wasmCall(ctx, s.m, "free", uint64(p))
		s.m.Memory().WriteUint32Le(p, p+4)
		s.m.Memory().Write(p+4, append([]byte(src), 0))
		sh := create(0x8b30)
		defer release(sh)
		s.d.invoke(ctx, s.m, "glShaderSource", []uint64{uint64(sh), 1, uint64(p), 0})
		compile(sh)
		var ok int32
		status(sh, 0x8b81, &ok)
		if ok == 0 {
			var b [2048]byte
			var n int32
			log(sh, 2048, &n, &b[0])
			return fmt.Errorf("GLSL compile: %s", b[:n])
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
}
