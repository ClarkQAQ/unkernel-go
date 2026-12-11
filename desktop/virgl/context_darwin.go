package virgl

import (
	"fmt"
	"github.com/ebitengine/purego"
)

func openGL() (contextGL, error) {
	h, err := purego.Dlopen("/System/Library/Frameworks/OpenGL.framework/OpenGL", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return contextGL{}, err
	}
	var choose func(*int32, *uintptr, *int32) int32
	var create func(uintptr, uintptr, *uintptr) int32
	var set func(uintptr) int32
	var release, releasePixel func(uintptr)
	purego.RegisterLibFunc(&choose, h, "CGLChoosePixelFormat")
	purego.RegisterLibFunc(&create, h, "CGLCreateContext")
	purego.RegisterLibFunc(&set, h, "CGLSetCurrentContext")
	purego.RegisterLibFunc(&release, h, "CGLReleaseContext")
	purego.RegisterLibFunc(&releasePixel, h, "CGLReleasePixelFormat")
	var pf, ctx uintptr
	var n int32
	// Accelerated offscreen CGL with the macOS 4.1 core profile.
	attrs := [...]int32{73, 99, 0x4100, 0}
	code := choose(&attrs[0], &pf, &n)
	if code == 0 && pf != 0 {
		code = create(pf, 0, &ctx)
		releasePixel(pf)
	}
	if code == 0 && ctx != 0 {
		code = set(ctx)
	}
	if code != 0 || ctx == 0 {
		if ctx != 0 {
			release(ctx)
		}
		purego.Dlclose(h)
		return contextGL{}, fmt.Errorf("CGL context: %d", code)
	}
	return contextGL{symbol: func(name string) uintptr { p, _ := purego.Dlsym(h, name); return p }, close: func() { set(0); release(ctx); purego.Dlclose(h) }, desktop: true}, nil
}
