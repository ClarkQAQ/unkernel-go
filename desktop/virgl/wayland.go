package virgl

import (
	"context"
	"encoding/binary"
	"image"
	"math"

	"unkernel/desktop/wayland"
)

// WaylandFrame resolves a virtio-gpu DMA-BUF to premultiplied RGBA pixels.
func (r *Renderer) WaylandFrame(ref wayland.GPURef) image.Image {
	if ref.External || ref.ID > math.MaxUint32 || ref.Width == 0 || ref.Height == 0 {
		return nil
	}
	var opaque bool
	switch ref.Format {
	case 0x34325258, 0x34324258:
		opaque = true // XRGB8888, XBGR8888
	case 0x34325241, 0x34324241: // ARGB8888, ABGR8888
	default:
		return nil
	}
	ctx := context.Background()
	var result *image.RGBA
	_ = r.run(ctx, func(s *session) error {
		p := heapAlloc(ctx, s.m, 24)
		defer wasmCall(ctx, s.m, "free", uint64(p))
		if int32(wasmCall(ctx, s.m, "kw_vgpu_info", ref.ID, uint64(p))) != 0 {
			return nil
		}
		info := heap(s.m, uint64(p), 24)
		width := binary.LittleEndian.Uint32(info[4:])
		height := binary.LittleEndian.Uint32(info[8:])
		format := binary.LittleEndian.Uint32(info[12:])
		hasAlpha := binary.LittleEndian.Uint32(info[20:]) != 0
		var rgb [3]byte
		var alpha byte
		switch format {
		case 1, 2:
			rgb, alpha = [3]byte{2, 1, 0}, 3
		case 3, 4:
			rgb, alpha = [3]byte{1, 2, 3}, 0
		case 67, 134:
			rgb, alpha = [3]byte{0, 1, 2}, 3
		case 68, 121:
			rgb, alpha = [3]byte{3, 2, 1}, 0
		default:
			return nil
		}
		pitch := uint64(ref.Stride)
		if pitch == 0 {
			pitch = uint64(width) * 4
		}
		if pitch < uint64(ref.Width)*4 || pitch == 0 || ref.Offset%4 != 0 || ref.Flags&^1 != 0 {
			return nil
		}
		if ref.Offset != 0 && ref.Modifier != 0 && ref.Modifier != 0x00ffffffffffffff {
			return nil
		}
		x, y := uint64(ref.Offset)%pitch/4, uint64(ref.Offset)/pitch
		if x+uint64(ref.Width) > uint64(width) || y+uint64(ref.Height) > uint64(height) || uint64(ref.Width) > math.MaxUint32/4/uint64(ref.Height) {
			return nil
		}
		img := image.NewRGBA(image.Rect(0, 0, int(ref.Width), int(ref.Height)))
		if e := s.read(ctx, uint32(ref.ID), uint32(x), uint32(y), ref.Width, ref.Height, img.Pix); e != nil {
			return e
		}
		for i := 0; i < len(img.Pix); i += 4 {
			px := img.Pix[i : i+4]
			a := byte(255)
			if !opaque && hasAlpha {
				a = px[alpha]
			}
			px[0], px[1], px[2], px[3] = px[rgb[0]], px[rgb[1]], px[rgb[2]], a
		}
		// virgl_read already applies the resource's Y_0_TOP. Wayland's Y_INVERT is independent.
		if ref.Flags&1 != 0 {
			tmp := make([]byte, img.Stride)
			for a, b := 0, len(img.Pix)-img.Stride; a < b; a, b = a+img.Stride, b-img.Stride {
				top, bot := img.Pix[a:a+img.Stride], img.Pix[b:b+img.Stride]
				copy(tmp, top)
				copy(top, bot)
				copy(bot, tmp)
			}
		}
		result = img
		return nil
	})
	if result == nil {
		return nil
	}
	return result
}
