package virgl

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"os"
	"testing"

	"github.com/ebitengine/purego"

	"unkernel/desktop/wayland"
	"unkernel/internal/testassets"
)

func testTexture(t testing.TB, width, height uint32) (*Renderer, func(uint32, uint32, []uint32, []byte)) {
	t.Helper()
	if os.Getenv("UNKERNEL_GPU_HARDWARE") != "1" {
		t.Skip("set UNKERNEL_GPU_HARDWARE=1 for a native GPU")
	}
	r, e := New(t.Context(), testassets.Bundle(t).Virgl)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { r.Close() })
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
	submit(0x204, 1, []uint32{77, 2, 2, 10, width, height, 1, 1, 0, 0, 0}, nil)
	submit(0x202, 1, []uint32{77}, nil)
	return r, submit
}

func BenchmarkWaylandReadback(b *testing.B) {
	const w, h = 1280, 800
	r, submit := testTexture(b, w, h)
	ref := wayland.GPURef{ID: 77, Width: w, Height: h, Stride: w * 4, Format: 0x34325258}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	submit(0x205, 1, []uint32{0, 0, 0, w, h, 1, 0, 0, 77, 0, w * 4, w * h * 4}, dst.Pix)
	for _, region := range []image.Rectangle{dst.Rect, image.Rect(50, 50, 818, 550), image.Rect(60, 60, 124, 124)} {
		b.Run(fmt.Sprintf("%dx%d", region.Dx(), region.Dy()), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := r.ReadWayland(ref, dst, region); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestNativeVirgl(t *testing.T) {
	r, submit := testTexture(t, 4, 4)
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
	ctx := t.Context()
	if err := r.run(ctx, func(s *session) error {
		p := heapAlloc(ctx, s.m, 8)
		defer wasmCall(ctx, s.m, "free", uint64(p))
		clear(heap(s.m, uint64(p), 8))
		s.d.invoke(ctx, s.m, "glGetFloatv", []uint64{0x846d, uint64(p)})
		lo, _ := s.m.Memory().ReadFloat32Le(p)
		hi, _ := s.m.Memory().ReadFloat32Le(p + 4)
		if !(lo > 0 && lo <= 1 && hi >= 1) {
			return fmt.Errorf("invalid GLES point size range [%g, %g]", lo, hi)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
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
	ref := wayland.GPURef{ID: 77, Width: 2, Height: 2, Format: 0x34325258, Offset: 20, Stride: 16, Flags: 1}
	frame := r.WaylandFrame(ref)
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
	partial := image.NewRGBA(frame.Bounds())
	if err := r.ReadWayland(ref, partial, image.Rect(1, 0, 2, 1)); err != nil {
		t.Fatal(err)
	}
	if partial.At(1, 0) != frame.At(1, 0) || partial.RGBAAt(0, 0).A != 0 || partial.RGBAAt(1, 1).A != 0 {
		t.Fatal("incorrect partial read of inverted buffer")
	}
	ref.Flags = 0
	if err := r.ReadWayland(ref, partial, image.Rect(0, 1, 2, 2)); err != nil {
		t.Fatal(err)
	}
	if partial.At(0, 1) != frame.At(0, 0) || partial.At(1, 1) != frame.At(1, 0) {
		t.Fatal("incorrect partial read of upright buffer")
	}
	if err := r.ReadWayland(ref, partial, image.Rect(1, 0, 3, 1)); err == nil {
		t.Fatal("accepted out-of-bounds damage")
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
