package media

import (
	"context"
	"github.com/shibukawa/hwcamera"
	"math"
	"sync"
)

const (
	yuyv uint32 = 0x56595559
	nv12 uint32 = 0x3231564e
	i420 uint32 = 0x32315559
)

type cameraStream struct {
	fps           float64
	mu            sync.Mutex
	cancel        context.CancelFunc
	width, height int
	fourcc        uint32
	latest        []byte
}

func (d *Devices) startCamera(a []uint64) {
	code := uint32(a[0])
	format := hwcamera.NV12
	switch code {
	case yuyv:
		format = hwcamera.YUYV
	case i420:
		format = hwcamera.I420
	case nv12:
	default:
		return
	}
	w, h := a[1], a[2]
	if w == 0 || h == 0 || w%2 != 0 || h%2 != 0 || a[3] == 0 || a[4] == 0 || w > math.MaxUint32/h/2 {
		return
	}
	s := &cameraStream{width: int(w), height: int(h), fourcc: code}
	ctx, cancel := context.WithCancel(d.ctx)
	s.cancel = cancel
	d.cam = s
	fps := float64(a[4]) / float64(a[3])
	s.fps = fps
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer cancel()
		cam, e := hwcamera.Open(ctx, d.cfg.CameraID, hwcamera.WithSize(s.width, s.height), hwcamera.WithFrameRate(fps), hwcamera.WithFormat(format))
		if e != nil {
			if ctx.Err() == nil {
				d.report("camera", e)
			}
			return
		}
		defer cam.Close()
		// The next capture uses the previous frame's storage after the swap.
		var next []byte
		for {
			frame, e := cam.Read(ctx)
			if e != nil {
				if ctx.Err() == nil {
					d.report("camera", e)
				}
				return
			}
			k := s.width * s.height * 3 / 2
			if code == yuyv {
				k = s.width * s.height * 2
			}
			if cap(next) < k {
				next = make([]byte, k)
			} else {
				next = next[:k]
			}
			ok := s.pack(next, frame)
			frame.Release()
			if ok {
				s.mu.Lock()
				s.latest, next = next, s.latest
				s.mu.Unlock()
			}
		}
	}()
}
func (s *cameraStream) copyFrame(dst []byte) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.latest) == 0 || len(dst) != len(s.latest) {
		return 0
	}
	return copy(dst, s.latest)
}
func (s *cameraStream) pack(dst []byte, f *hwcamera.Frame) bool {
	w, h := s.width, s.height
	sw, sh := f.Width, f.Height
	if sw <= 0 || sh <= 0 {
		return false
	}
	offset := 0
	plane := func(i, dw, dh, srcW, srcH, unit int) bool {
		if i >= len(f.Planes) || i >= len(f.Strides) || dw <= 0 || dh <= 0 || srcW <= 0 || srcH <= 0 {
			return false
		}
		stride := f.Strides[i]
		data := f.Planes[i]
		row := dw * unit
		if stride < srcW*unit || int64(srcH-1)*int64(stride)+int64(srcW*unit) > int64(len(data)) || dh*row > len(dst)-offset {
			return false
		}
		for y := 0; y < dh; y++ {
			src := data[(y*srcH/dh)*stride:]
			out := dst[offset : offset+row]
			if dw == srcW {
				copy(out, src[:row])
			} else {
				for x := 0; x < dw; x++ {
					j := x * srcW / dw * unit
					copy(out[x*unit:(x+1)*unit], src[j:j+unit])
				}
			}
			offset += row
		}
		return true
	}
	switch s.fourcc {
	case yuyv:
		return plane(0, w/2, h, sw/2, sh, 4)
	case nv12:
		return plane(0, w, h, sw, sh, 1) && plane(1, w/2, h/2, sw/2, sh/2, 2)
	case i420:
		return plane(0, w, h, sw, sh, 1) && plane(1, w/2, h/2, sw/2, sh/2, 1) && plane(2, w/2, h/2, sw/2, sh/2, 1)
	}
	return false
}
