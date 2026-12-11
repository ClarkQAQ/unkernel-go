// Package desktop presents the guest framebuffer in a native GPU-backed window.
package desktop

import (
	"context"
	"image"

	"github.com/gogpu/gogpu"
	"github.com/gogpu/gogpu/input"
	"unkernel/desktop/display"
	"unkernel/desktop/internal/evdev"
)

// Run owns the caller's main thread until the window is closed or ctx ends.
func Run(ctx context.Context, screen *display.Device) error {
	state, _ := screen.Snapshot()
	app := gogpu.NewApp(gogpu.DefaultConfig().WithContinuousRender(true).WithTitle("unkernel").WithSize(state.Offered.Width, state.Offered.Height))
	stop := context.AfterFunc(ctx, app.Quit)
	defer stop()
	var texture *gogpu.Texture
	var img *image.NRGBA
	var renderErr error
	app.OnClose(func() {
		if texture != nil {
			texture.Destroy()
		}
	})
	app.OnResize(func(w, h int) { screen.SetSize(display.Size{Width: w, Height: h}) })
	app.OnUpdate(func(float64) {
		if ctx.Err() != nil {
			app.Quit()
			return
		}
		keyboard := app.Input().Keyboard()
		for k, code := range evdev.Poll {
			if code == 0 {
				continue
			}
			var value int32
			if keyboard.JustPressed(input.Key(k)) {
				value = 1
			} else if !keyboard.JustReleased(input.Key(k)) {
				continue
			}
			screen.Input(display.Event{Type: 1, Code: code, Value: value}, display.Event{})
		}
		mouse := app.Input().Mouse()
		x, y := mouse.Position()
		w, h := app.Size()
		dx, dy := mouse.Delta()
		if (dx != 0 || dy != 0) && w > 0 && h > 0 {
			screen.Input(display.Event{Device: 2, Type: 3, Value: int32(max(0, min(float32(32767), x/float32(w)*32767)))}, display.Event{Device: 2, Type: 3, Code: 1, Value: int32(max(0, min(float32(32767), y/float32(h)*32767)))}, display.Event{Device: 2})
			screen.Input(display.Event{Device: 1, Type: 2, Value: int32(dx)}, display.Event{Device: 1, Type: 2, Code: 1, Value: int32(dy)}, display.Event{Device: 1})
		}
		for i := input.MouseButton(0); i < 3; i++ {
			value := int32(0)
			if mouse.JustPressed(i) {
				value = 1
			} else if !mouse.JustReleased(i) {
				continue
			}
			for _, dev := range []uint16{1, 2} {
				screen.Input(display.Event{Device: dev, Type: 1, Code: 0x110 + uint16(i), Value: value}, display.Event{Device: dev})
			}
		}
		_, scroll := mouse.Scroll()
		if scroll != 0 {
			for _, dev := range []uint16{1, 2} {
				screen.Input(display.Event{Device: dev, Type: 2, Code: 8, Value: int32(scroll)}, display.Event{Device: dev})
			}
		}
	})
	app.OnDraw(func(dc *gogpu.Context) {
		dc.Clear(0, 0, 0, 1)
		frame := screen.Frame(img)
		if frame == nil {
			return
		}
		img = frame
		w, h := img.Bounds().Dx(), img.Bounds().Dy()
		if texture == nil || texture.Width() != w || texture.Height() != h {
			if texture != nil {
				texture.Destroy()
			}
			texture, renderErr = dc.Renderer().NewTextureFromRGBA(w, h, img.Pix)
		} else {
			renderErr = texture.UpdateData(img.Pix)
		}
		if renderErr == nil {
			dw, dh := app.PhysicalSize()
			renderErr = dc.DrawTextureScaled(texture, 0, 0, float32(dw), float32(dh))
		}
		if renderErr != nil {
			app.Quit()
		}
	})
	if err := app.Run(); err != nil {
		return err
	}
	return renderErr
}
