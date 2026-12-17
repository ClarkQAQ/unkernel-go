package virgl

import (
	"context"
	"encoding/binary"
	"errors"
	"image"
	"math"

	"unkernel/desktop/wayland"
)

// WaylandFrame resolves a virtio-gpu DMA-BUF to premultiplied RGBA pixels.
func (r *Renderer) WaylandFrame(ref wayland.GPURef) image.Image {
	if !validRef(ref) {
		return nil
	}
	img := image.NewRGBA(image.Rect(0, 0, int(ref.Width), int(ref.Height)))
	if err := r.ReadWayland(ref, img, img.Rect); err != nil {
		return nil
	}
	return img
}

func validRef(ref wayland.GPURef) bool {
	return !ref.External && ref.ID <= math.MaxUint32 && ref.Width > 0 && ref.Height > 0 &&
		uint64(ref.Width)*uint64(ref.Height) <= (256<<20)/4
}

var errBuffer = errors.New("invalid virgl Wayland buffer")

// ReadWayland converts a damaged region directly from the renderer heap.
func (r *Renderer) ReadWayland(ref wayland.GPURef, dst *image.RGBA, damage image.Rectangle) error {
	if !validRef(ref) || damage.Empty() || !damage.In(dst.Rect) || !damage.In(image.Rect(0, 0, int(ref.Width), int(ref.Height))) {
		return errBuffer
	}
	var opaque bool
	switch ref.Format {
	case 0x34325258, 0x34324258:
		opaque = true // XRGB8888, XBGR8888
	case 0x34325241, 0x34324241: // ARGB8888, ABGR8888
	default:
		return errBuffer
	}
	ctx := context.Background()
	return r.run(ctx, func(s *session) error {
		p := heapAlloc(ctx, s.m, 24)
		defer wasmCall(ctx, s.m, "free", uint64(p))
		if int32(wasmCall(ctx, s.m, "kw_vgpu_info", ref.ID, uint64(p))) != 0 {
			return errBuffer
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
			return errBuffer
		}
		pitch := uint64(ref.Stride)
		if pitch == 0 {
			pitch = uint64(width) * 4
		}
		if pitch < uint64(ref.Width)*4 || pitch == 0 || ref.Offset%4 != 0 || ref.Flags&^1 != 0 {
			return errBuffer
		}
		if ref.Offset != 0 && ref.Modifier != 0 && ref.Modifier != 0x00ffffffffffffff {
			return errBuffer
		}
		x, y := uint64(ref.Offset)%pitch/4, uint64(ref.Offset)/pitch
		if x+uint64(ref.Width) > uint64(width) || y+uint64(ref.Height) > uint64(height) {
			return errBuffer
		}
		x += uint64(damage.Min.X)
		inverted := ref.Flags&1 != 0
		if inverted {
			y += uint64(ref.Height) - uint64(damage.Max.Y)
		} else {
			y += uint64(damage.Min.Y)
		}
		return s.withPixels(ctx, uint32(ref.ID), uint32(x), uint32(y), uint32(damage.Dx()), uint32(damage.Dy()), func(pixels []byte) {
			stride := 4 * damage.Dx()
			for row := range damage.Dy() {
				at := dst.PixOffset(damage.Min.X, damage.Min.Y+row)
				out := dst.Pix[at : at+stride]
				src := row
				if inverted {
					src = damage.Dy() - 1 - row
				}
				data := pixels[src*stride : (src+1)*stride]
				if rgb[0] == 0 && !opaque && hasAlpha {
					copy(out, data)
					continue
				}
				for i := 0; i < len(data); i += 4 {
					px := data[i : i+4]
					a := byte(255)
					if !opaque && hasAlpha {
						a = px[alpha]
					}
					out[i], out[i+1], out[i+2], out[i+3] = px[rgb[0]], px[rgb[1]], px[rgb[2]], a
				}
			}
		})
	})
}
