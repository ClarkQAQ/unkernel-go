package virgl

import (
	"fmt"
	"golang.org/x/sys/windows"
)

func openGL() (contextGL, error) {
	gl := windows.NewLazySystemDLL("opengl32.dll")
	u := windows.NewLazySystemDLL("user32.dll")
	g := windows.NewLazySystemDLL("gdi32.dll")
	var class = [7]uint16{'S', 'T', 'A', 'T', 'I', 'C', 0}
	wnd, _, err := u.NewProc("CreateWindowExW").Call(0, ptr(&class[0]), 0, 0, 0, 0, 1, 1, 0, 0, 0, 0)
	if wnd == 0 {
		return contextGL{}, err
	}
	dc, _, _ := u.NewProc("GetDC").Call(wnd)
	pfd := [40]byte{40, 0, 1, 0, 36, 0, 0, 0, 0, 24}
	pfd[23] = 24
	fmtID, _, _ := g.NewProc("ChoosePixelFormat").Call(dc, ptr(&pfd[0]))
	set, _, _ := g.NewProc("SetPixelFormat").Call(dc, fmtID, ptr(&pfd[0]))
	var ctx uintptr
	makeCurrent := gl.NewProc("wglMakeCurrent")
	del := gl.NewProc("wglDeleteContext")
	proc := gl.NewProc("wglGetProcAddress")
	cleanup := func() {
		makeCurrent.Call(0, 0)
		if ctx != 0 {
			del.Call(ctx)
		}
		u.NewProc("ReleaseDC").Call(wnd, dc)
		u.NewProc("DestroyWindow").Call(wnd)
	}
	if set != 0 {
		ctx, _, _ = gl.NewProc("wglCreateContext").Call(dc)
	}
	ok, _, _ := makeCurrent.Call(dc, ctx)
	if ctx == 0 || ok == 0 {
		cleanup()
		return contextGL{}, fmt.Errorf("WGL context creation failed")
	}
	symbol := func(n string) uintptr {
		if p := gl.NewProc(n); p.Find() == nil {
			return p.Addr()
		}
		b, _ := windows.BytePtrFromString(n)
		p, _, _ := proc.Call(ptr(b))
		if p <= 3 || p == ^uintptr(0) {
			return 0
		}
		return p
	}
	return contextGL{symbol: symbol, close: cleanup, desktop: true}, nil
}
