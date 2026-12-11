package video

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ebitengine/purego"
	hw "github.com/shibukawa/hwmediacodec"
)

const vp9Codec = 0x76703039       // 'vp09'
const nv12VideoRange = 0x34323076 // '420v'

type vtCallback struct{ function, ref uintptr }

var vt struct {
	load                                                       sync.Once
	ready                                                      bool
	callback                                                   uintptr
	register                                                   func(uint32)
	hardware                                                   func(uint32) bool
	release                                                    func(uintptr)
	retain                                                     func(uintptr) uintptr
	dict                                                       func(uintptr, *uintptr, *uintptr, int, uintptr, uintptr) uintptr
	text                                                       func(uintptr, string, uint32) uintptr
	data                                                       func(uintptr, *byte, int) uintptr
	number                                                     func(uintptr, int, *uint32) uintptr
	format                                                     func(uintptr, uint32, int32, int32, uintptr, *uintptr) int32
	session                                                    func(uintptr, uintptr, uintptr, uintptr, *vtCallback, *uintptr) int32
	invalidate                                                 func(uintptr)
	block                                                      func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uint32, *uintptr) int32
	fill                                                       func(*byte, uintptr, uintptr, uintptr) int32
	sample                                                     func(uintptr, uintptr, uintptr, int, int, uintptr, int, *uintptr, *uintptr) int32
	decode                                                     func(uintptr, uintptr, uint32, uintptr, *uint32) int32
	wait                                                       func(uintptr) int32
	lock, unlock                                               func(uintptr, uint64) int32
	width, height, planes                                      func(uintptr) uintptr
	stride                                                     func(uintptr, uintptr) uintptr
	base                                                       func(uintptr, uintptr) *byte
	pixelFormat                                                func(uintptr) uint32
	dictKeys, dictValues, pixelKey, hardwareKey, yes, atomsKey uintptr
}

func vtLoad() {
	open := func(n string) uintptr {
		h, _ := purego.Dlopen("/System/Library/Frameworks/"+n+".framework/"+n, purego.RTLD_LAZY|purego.RTLD_LOCAL)
		return h
	}
	cf, cm, cv, v := open("CoreFoundation"), open("CoreMedia"), open("CoreVideo"), open("VideoToolbox")
	ok := true
	sym := func(h uintptr, n string) uintptr {
		p, e := purego.Dlsym(h, n)
		if h == 0 || e != nil {
			ok = false
			return 0
		}
		return p
	}
	bind := func(h uintptr, n string, fn any) {
		if p := sym(h, n); p != 0 {
			purego.RegisterFunc(fn, p)
		}
	}
	var copyPointer func(*uintptr, uintptr, uintptr) uintptr
	libSystem, _ := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	bind(libSystem, "memcpy", &copyPointer)
	ref := func(h uintptr, n string) uintptr {
		p := sym(h, n)
		if p == 0 {
			return 0
		}
		var value uintptr
		if copyPointer != nil {
			copyPointer(&value, p, unsafe.Sizeof(value))
		}
		return value
	}
	bind(cf, "CFRelease", &vt.release)
	bind(cf, "CFRetain", &vt.retain)
	bind(cf, "CFDictionaryCreate", &vt.dict)
	bind(cf, "CFDataCreate", &vt.data)
	bind(cf, "CFNumberCreate", &vt.number)
	bind(cf, "CFStringCreateWithCString", &vt.text)
	bind(cm, "CMVideoFormatDescriptionCreate", &vt.format)
	bind(cm, "CMBlockBufferCreateWithMemoryBlock", &vt.block)
	bind(cm, "CMBlockBufferReplaceDataBytes", &vt.fill)
	bind(cm, "CMSampleBufferCreateReady", &vt.sample)
	bind(cv, "CVPixelBufferLockBaseAddress", &vt.lock)
	bind(cv, "CVPixelBufferUnlockBaseAddress", &vt.unlock)
	bind(cv, "CVPixelBufferGetWidth", &vt.width)
	bind(cv, "CVPixelBufferGetHeight", &vt.height)
	bind(cv, "CVPixelBufferGetPlaneCount", &vt.planes)
	bind(cv, "CVPixelBufferGetPixelFormatType", &vt.pixelFormat)
	bind(cv, "CVPixelBufferGetBytesPerRowOfPlane", &vt.stride)
	bind(cv, "CVPixelBufferGetBaseAddressOfPlane", &vt.base)
	bind(v, "VTIsHardwareDecodeSupported", &vt.hardware)
	bind(v, "VTRegisterSupplementalVideoDecoderIfAvailable", &vt.register)
	bind(v, "VTDecompressionSessionCreate", &vt.session)
	bind(v, "VTDecompressionSessionInvalidate", &vt.invalidate)
	bind(v, "VTDecompressionSessionDecodeFrame", &vt.decode)
	bind(v, "VTDecompressionSessionWaitForAsynchronousFrames", &vt.wait)
	vt.dictKeys = sym(cf, "kCFTypeDictionaryKeyCallBacks")
	vt.dictValues = sym(cf, "kCFTypeDictionaryValueCallBacks")
	vt.pixelKey = ref(cv, "kCVPixelBufferPixelFormatTypeKey")
	vt.hardwareKey = ref(v, "kVTVideoDecoderSpecification_RequireHardwareAcceleratedVideoDecoder")
	vt.yes = ref(cf, "kCFBooleanTrue")
	vt.atomsKey = ref(cm, "kCMFormatDescriptionExtension_SampleDescriptionExtensionAtoms")
	if ok {
		vt.register(vp9Codec)
		vt.ready = vt.hardware(vp9Codec)
		vt.callback = purego.NewCallback(vtOutput)
	}
}
func vp9Available() bool          { vt.load.Do(vtLoad); return vt.ready }
func vtDict(k, v uintptr) uintptr { return vt.dict(0, &k, &v, 1, vt.dictKeys, vt.dictValues) }

type vp9Decoder struct {
	format, session uintptr
	frames          []*hw.Frame
	flushed         bool
}

func newVP9(w, h int) (hw.Decoder, error) {
	if !vp9Available() {
		return nil, errors.New("VP9 hardware decoder unavailable")
	}
	tag := vt.text(0, "vpcC", 0x08000100)
	defer vt.release(tag)
	config := []byte{1, 0, 0, 0, 0, 31, 0x82, 1, 1, 1, 0, 0}
	data := vt.data(0, &config[0], len(config))
	defer vt.release(data)
	atom := vtDict(tag, data)
	defer vt.release(atom)
	ext := vtDict(vt.atomsKey, atom)
	defer vt.release(ext)
	d := &vp9Decoder{}
	if rc := vt.format(0, vp9Codec, int32(w), int32(h), ext, &d.format); rc != 0 {
		return nil, fmt.Errorf("VP9 format: %d", rc)
	}
	pf := uint32(nv12VideoRange)
	number := vt.number(0, 3, &pf)
	defer vt.release(number)
	pixels := vtDict(vt.pixelKey, number)
	defer vt.release(pixels)
	spec := vtDict(vt.hardwareKey, vt.yes)
	defer vt.release(spec)
	cb := vtCallback{function: vt.callback}
	if rc := vt.session(0, d.format, spec, pixels, &cb, &d.session); rc != 0 {
		d.Close()
		return nil, fmt.Errorf("VP9 VideoToolbox session: %d", rc)
	}
	return d, nil
}

type vtResult struct {
	mu     sync.Mutex
	frame  uintptr
	status int32
}

var vp9Outputs sync.Map
var vp9ID atomic.Uint64

func vtOutput(_, key uintptr, status int32, _ uint32, im uintptr) uintptr {
	if v, ok := vp9Outputs.Load(key); ok {
		r := v.(*vtResult)
		r.mu.Lock()
		r.status = status
		if im != 0 {
			if r.frame != 0 {
				vt.release(r.frame)
			}
			r.frame = vt.retain(im)
		}
		r.mu.Unlock()
	}
	return 0
}
func (d *vp9Decoder) Send(ctx context.Context, p hw.Packet) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.session == 0 || len(p.Data) == 0 {
		return errors.New("invalid VP9 packet")
	}
	d.flushed = false
	n := uintptr(len(p.Data))
	var block, sample uintptr
	if rc := vt.block(0, 0, n, 0, 0, 0, n, 0, &block); rc != 0 {
		return fmt.Errorf("VP9 block buffer: %d", rc)
	}
	defer vt.release(block)
	if rc := vt.fill(&p.Data[0], block, 0, n); rc != 0 {
		return fmt.Errorf("VP9 copy: %d", rc)
	}
	if rc := vt.sample(0, block, d.format, 1, 0, 0, 1, &n, &sample); rc != 0 {
		return fmt.Errorf("VP9 sample: %d", rc)
	}
	defer vt.release(sample)
	key := uintptr(vp9ID.Add(1))
	r := new(vtResult)
	vp9Outputs.Store(key, r)
	defer vp9Outputs.Delete(key)
	var info uint32
	rc := vt.decode(d.session, sample, 0, key, &info)
	wait := vt.wait(d.session)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frame != 0 {
		defer vt.release(r.frame)
	}
	if rc != 0 || wait != 0 || r.status != 0 {
		return fmt.Errorf("VP9 VideoToolbox decode: %d/%d/%d", rc, wait, r.status)
	}
	if r.frame == 0 {
		return errors.New("VP9 decoder produced no picture")
	}
	pix := r.frame
	if vt.pixelFormat(pix) != nv12VideoRange || vt.planes(pix) != 2 {
		return errors.New("VP9 output was not NV12")
	}
	if rc := vt.lock(pix, 1); rc != 0 {
		return fmt.Errorf("VP9 pixel buffer lock: %d", rc)
	}
	defer vt.unlock(pix, 1)
	w, h := int(vt.width(pix)), int(vt.height(pix))
	f := &hw.Frame{Format: hw.NV12, Width: w, Height: h, PTS: p.PTS}
	for i := 0; i < 2; i++ {
		rows := h
		if i == 1 {
			rows = (h + 1) / 2
		}
		stride := int(vt.stride(pix, uintptr(i)))
		addr := vt.base(pix, uintptr(i))
		if stride < w || addr == nil {
			return errors.New("incomplete VP9 plane")
		}
		f.Strides = append(f.Strides, stride)
		f.Planes = append(f.Planes, append([]byte(nil), unsafe.Slice(addr, stride*rows)...))
	}
	d.frames = append(d.frames, f)
	return nil
}
func (d *vp9Decoder) Receive(context.Context) (*hw.Frame, error) {
	if len(d.frames) == 0 {
		if d.flushed {
			return nil, io.EOF
		}
		return nil, hw.ErrAgain
	}
	f := d.frames[0]
	d.frames[0] = nil
	d.frames = d.frames[1:]
	return f, nil
}
func (d *vp9Decoder) Flush(context.Context) error { d.flushed = true; return nil }
func (d *vp9Decoder) Close() error {
	if d.session != 0 {
		vt.invalidate(d.session)
		vt.release(d.session)
		d.session = 0
	}
	if d.format != 0 {
		vt.release(d.format)
		d.format = 0
	}
	d.frames = nil
	return nil
}
