package virgl

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/ebitengine/purego"
	"math"
)

// Command submits a virtio-gpu control packet with packed transfer data.
func (r *Renderer) Command(ctx context.Context, cmd, data []byte) (code uint32, err error) {
	if len(cmd) < 24 {
		return 0x1205, nil
	}
	err = r.run(ctx, func(s *session) error {
		c := heapAlloc(ctx, s.m, uint32(len(cmd)))
		defer wasmCall(ctx, s.m, "free", uint64(c))
		s.m.Memory().Write(c, cmd)
		var p uint32
		if len(data) != 0 {
			p = heapAlloc(ctx, s.m, uint32(len(data)))
			defer wasmCall(ctx, s.m, "free", uint64(p))
			if binary.LittleEndian.Uint32(cmd) != 0x206 {
				s.m.Memory().Write(p, data)
			}
		}
		code = uint32(wasmCall(ctx, s.m, "kw_vgpu_command", uint64(c), uint64(len(cmd)), uint64(p), uint64(len(data))))
		if code == 0 && binary.LittleEndian.Uint32(cmd) == 0x206 {
			copy(data, heap(s.m, uint64(p), uint64(len(data))))
		}
		if code == 0 && cmd[4]&1 != 0 {
			var finish func()
			purego.RegisterFunc(&finish, s.d.symbol("glFinish"))
			finish()
		}
		return nil
	})
	return
}
func (r *Renderer) Format(ctx context.Context, id uint32) (layout uint32, err error) {
	err = r.run(ctx, func(s *session) error { layout = uint32(wasmCall(ctx, s.m, "kw_vgpu_format", uint64(id))); return nil })
	return
}
func (r *Renderer) Read(ctx context.Context, id, x, y, w, h uint32, dst []byte) error {
	return r.run(ctx, func(s *session) error { return s.read(ctx, id, x, y, w, h, dst) })
}
func (s *session) read(ctx context.Context, id, x, y, w, h uint32, dst []byte) error {
	if w == 0 || h == 0 || len(dst) > math.MaxUint32 || uint64(w) > math.MaxUint32/uint64(h)/4 || uint64(w)*uint64(h)*4 != uint64(len(dst)) {
		return errors.New("invalid virgl readback size")
	}
	return s.withPixels(ctx, id, x, y, w, h, func(pixels []byte) { copy(dst, pixels) })
}

// The view is valid only on the render thread, before the renderer frees it.
func (s *session) withPixels(ctx context.Context, id, x, y, w, h uint32, use func([]byte)) error {
	size := w * h * 4
	p := heapAlloc(ctx, s.m, size)
	defer wasmCall(ctx, s.m, "free", uint64(p))
	n := int32(wasmCall(ctx, s.m, "kw_vgpu_read", uint64(id), uint64(x), uint64(y), uint64(w), uint64(h), 4, uint64(p)))
	if n != 0 {
		return fmt.Errorf("virgl read: %d", n)
	}
	use(heap(s.m, uint64(p), uint64(size)))
	return nil
}
