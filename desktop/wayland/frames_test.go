package wayland

import (
	"image"
	"image/color"
	"testing"
)

func TestGPUDamage(t *testing.T) {
	c := &Compositor{}
	s := &surface{}
	ref := GPURef{Width: 80, Height: 40}
	var damage image.Rectangle
	c.cfg.ReadGPU = func(_ GPURef, dst *image.RGBA, r image.Rectangle) error {
		if r.Empty() || !r.In(dst.Rect) {
			t.Fatalf("invalid read %v in %v", r, dst.Rect)
		}
		damage = r
		return nil
	}
	var rects []byte
	for _, v := range []uint32{5, 3, 10, 2, 4, 8, 14, 10} {
		rects = le.AppendUint32(rects, v)
	}
	check := func(want image.Rectangle) {
		t.Helper()
		if err := c.readGPU(s, ref, rects); err != nil || !s.GPU || damage != want || s.damage != want {
			t.Fatalf("damage %v, want %v, error %v", damage, want, err)
		}
	}
	check(image.Rect(0, 0, 80, 40))
	first := s.img
	check(image.Rect(4, 3, 18, 18))
	if s.img != first {
		t.Fatal("reallocated buffer on partial update")
	}
	le.PutUint32(rects, 100)
	le.PutUint32(rects[16:], 100)
	damage = image.Rectangle{}
	check(image.Rectangle{})
	le.PutUint32(rects, 5)
	ref.Height = 60
	check(image.Rect(0, 0, 80, 60))
	read := c.cfg.ReadGPU
	c.cfg.ReadGPU = func(GPURef, *image.RGBA, image.Rectangle) error { return badFrame }
	if err := c.readGPU(s, ref, rects); err == nil || s.GPU {
		t.Fatal("failed read presented")
	}
	c.cfg.ReadGPU = read
	check(image.Rect(0, 0, 80, 60))
}

func TestFrameSince(t *testing.T) {
	id := ID{1, 1}
	s := &surface{}
	c := &Compositor{surfaces: map[ID]*surface{id: s}}
	s.buffer(80, 40)
	s.Generation = 1
	full := c.Frame(id)
	if full.Rect != s.img.Rect {
		t.Fatal(full.Rect)
	}
	if unchanged, n := c.FrameSince(id, 1); unchanged != nil || n != 1 {
		t.Fatal("unchanged frame copied")
	}
	s.buffer(80, 40)
	s.damage = image.Rect(21, 13, 24, 18)
	pixel := color.RGBA{R: 210, A: 255}
	s.img.SetRGBA(22, 15, pixel)
	s.Generation++
	delta, n := c.FrameSince(id, 1)
	if n != 2 || delta.Rect != s.damage || delta.Stride != 12 || delta.RGBAAt(22, 15) != pixel {
		t.Fatal("incorrect region")
	}
	s.img.SetRGBA(22, 15, color.RGBA{})
	if delta.RGBAAt(22, 15) != pixel || full.RGBAAt(22, 15) != (color.RGBA{}) {
		t.Fatal("mutable frame shared with caller")
	}
	s.buffer(80, 40)
	s.Generation++
	if img, n := c.FrameSince(id, 2); img != nil || n != 3 {
		t.Fatal("empty commit")
	}
	if img, n := c.FrameSince(id, 1); img.Rect != full.Rect || n != 3 {
		t.Fatal("missed commit must refresh the whole frame")
	}
	s.buffer(100, 48)
	s.Generation++
	if img, n := c.FrameSince(id, 3); img.Rect != s.img.Rect || n != 4 {
		t.Fatal("resize must refresh the whole frame")
	}
	delete(c.surfaces, id)
	if img, n := c.FrameSince(id, 4); img != nil || n != 0 {
		t.Fatal("stale surface")
	}
}

func BenchmarkFrameSince(b *testing.B) {
	id := ID{1, 1}
	s := &surface{}
	s.buffer(1280, 800)
	s.Generation = 2
	c := &Compositor{surfaces: map[ID]*surface{id: s}}
	for _, tc := range []struct {
		name string
		rect image.Rectangle
	}{
		{"full", s.img.Rect},
		{"scroll", image.Rect(80, 60, 1104, 700)},
		{"line", image.Rect(80, 60, 720, 78)},
		{"cursor", image.Rect(80, 60, 88, 78)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s.damage = tc.rect
			b.ReportAllocs()
			for b.Loop() {
				c.FrameSince(id, 1)
			}
		})
	}
}
