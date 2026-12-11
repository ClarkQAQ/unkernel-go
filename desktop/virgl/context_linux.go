package virgl

import (
	"errors"
	"github.com/ebitengine/purego"
)

func openGL() (contextGL, error) {
	egl, e := purego.Dlopen("libEGL.so.1", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if e != nil {
		return contextGL{}, e
	}
	gl, e := purego.Dlopen("libGLESv2.so.2", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if e != nil {
		purego.Dlclose(egl)
		return contextGL{}, e
	}
	var get func(uintptr) uintptr
	var init func(uintptr, *int32, *int32) uint32
	var bind func(uint32) uint32
	var choose func(uintptr, *int32, *uintptr, int32, *int32) uint32
	var create func(uintptr, uintptr, uintptr, *int32) uintptr
	var surface func(uintptr, uintptr, *int32) uintptr
	var makeCurrent func(uintptr, uintptr, uintptr, uintptr) uint32
	var end func(uintptr) uint32
	var destroyContext, destroySurface func(uintptr, uintptr) uint32
	var proc func(string) uintptr
	for k, p := range map[string]any{"eglGetDisplay": &get, "eglInitialize": &init, "eglBindAPI": &bind, "eglChooseConfig": &choose, "eglCreateContext": &create, "eglCreatePbufferSurface": &surface, "eglMakeCurrent": &makeCurrent, "eglDestroySurface": &destroySurface, "eglDestroyContext": &destroyContext, "eglTerminate": &end, "eglGetProcAddress": &proc} {
		purego.RegisterLibFunc(p, egl, k)
	}
	var major, minor, n int32
	var cfg, d, ctx, s uintptr
	if sym := proc("eglGetPlatformDisplayEXT"); sym != 0 {
		var getPlat func(uint32, uintptr, uintptr) uintptr
		purego.RegisterFunc(&getPlat, sym)
		d = getPlat(0x31dd, 0, 0)
	}
	if d == 0 || init(d, &major, &minor) == 0 {
		d = get(0)
		if d != 0 && init(d, &major, &minor) == 0 {
			d = 0
		}
	}
	cleanup := func() {
		if d != 0 {
			makeCurrent(d, 0, 0, 0)
			if s != 0 {
				destroySurface(d, s)
			}
			if ctx != 0 {
				destroyContext(d, ctx)
			}
			end(d)
		}
		purego.Dlclose(gl)
		purego.Dlclose(egl)
	}
	if d != 0 && bind(0x30a0) != 0 && choose(d, &[]int32{0x3033, 1, 0x3040, 0x40, 0x3024, 8, 0x3023, 8, 0x3022, 8, 0x3038}[0], &cfg, 1, &n) != 0 && n != 0 {
		ctx = create(d, cfg, 0, &[]int32{0x3098, 3, 0x3038}[0])
		s = surface(d, cfg, &[]int32{0x3057, 1, 0x3056, 1, 0x3038}[0])
	}
	if ctx == 0 || s == 0 || makeCurrent(d, s, s, ctx) == 0 {
		cleanup()
		return contextGL{}, errors.New("EGL could not initialize an offscreen GLES 3 context")
	}
	return contextGL{symbol: func(n string) uintptr {
		if p, e := purego.Dlsym(gl, n); e == nil {
			return p
		}
		return proc(n)
	}, close: cleanup}, nil
}
