// Package waylandwindow presents guest xdg_toplevel surfaces as native OS windows.
package waylandwindow

import (
	"context"
	"errors"
	"image"
	"math"
	"sort"

	"github.com/gogpu/gogpu"
	"github.com/gogpu/gpucontext"
	"unkernel/desktop/internal/evdev"
	"unkernel/desktop/wayland"
)

type view struct {
	id       wayland.ID
	win      *gogpu.Window
	root     wayland.Surface
	layers   []wayland.Surface
	textures map[wayland.ID]*texture
	hover    wayland.ID
}
type texture struct {
	generation uint64
	tex        *gogpu.Texture
}
type desktop struct {
	app     *gogpu.App
	comp    *wayland.Compositor
	views   map[wayland.ID]*view
	primary *view
	focused wayland.ID
	single  bool
	err     error
}

// Run must be called on the main thread. It returns when ctx ends or the compositor closes.
func Run(ctx context.Context, c *wayland.Compositor) error {
	return run(ctx, c, image.Point{})
}

// RunSingle presents a nested Wayland desktop in one host-sized window.
// Like Run, it must be called on the main thread.
func RunSingle(ctx context.Context, c *wayland.Compositor, width, height int) error {
	if width <= 0 || height <= 0 {
		return errors.New("invalid window size")
	}
	return run(ctx, c, image.Pt(width, height))
}

func run(ctx context.Context, c *wayland.Compositor, size image.Point) error {
	if c == nil {
		return errors.New("missing Wayland compositor")
	}
	var first wayland.Surface
	for first.Surface == 0 {
		for _, s := range c.Surfaces() {
			if s.Role == wayland.Toplevel && s.Generation > 0 && s.Width > 0 {
				first = s
				break
			}
		}
		if first.Surface != 0 {
			break
		}
		select {
		case <-ctx.Done():
			return nil
		case <-c.Done():
			return nil
		case <-c.Updates():
		}
	}
	cfg := windowConfig(first)
	single := size.X != 0
	if single {
		cfg = cfg.WithSize(size.X, size.Y)
	}
	redraw, stopRedraw := context.WithCancel(ctx)
	defer stopRedraw()
	d := &desktop{app: gogpu.NewApp(cfg), comp: c, views: map[wayland.ID]*view{}, single: single}
	// The native application owns the event loop even when its first guest window closes.
	d.app.OnUpdate(func(float64) {
		select {
		case <-ctx.Done():
			d.app.Quit()
			return
		case <-c.Done():
			d.app.Quit()
			return
		default:
		}
		if d.primary == nil {
			go func() {
				for {
					select {
					case <-redraw.Done():
						d.app.RequestRedraw()
						return
					case <-c.Done():
						d.app.RequestRedraw()
						return
					case <-c.Updates():
						d.app.RequestRedraw()
					}
				}
			}()
			d.primary = &view{win: d.app.PrimaryWindow()}
			d.bind(d.primary, first)
			if d.single {
				d.focus(first.ID)
				d.app.OnFocus(func(focused bool) {
					if focused {
						d.focus(first.ID)
					} else {
						d.focus(wayland.ID{})
					}
				})
				d.app.OnResize(d.resizeDesktop)
				d.resizeDesktop(d.primary.win.Size())
			}
		}
		d.sync()
	})
	d.app.OnClose(func() {
		for _, v := range d.views {
			v.release()
		}
	})
	return errors.Join(d.app.Run(), d.err)
}

func (d *desktop) resizeDesktop(w, h int) {
	if w <= 0 || h <= 0 {
		return
	}
	d.comp.SetDesktop(w, h)
	d.comp.Resize(d.primary.id, w, h)
}

func logical(s wayland.Surface) (w, h int) {
	if s.ViewWidth > 0 && s.ViewHeight > 0 {
		return s.ViewWidth, s.ViewHeight
	}
	scale := max(1, s.Scale)
	return max(1, s.Width/scale), max(1, s.Height/scale)
}
func windowConfig(s wayland.Surface) gogpu.Config {
	w, h := logical(s)
	title := s.Title
	if title == "" {
		title = s.AppID
	}
	return gogpu.DefaultConfig().WithTitle(title).WithSize(w, h)
}
func (v *view) release() {
	for _, t := range v.textures {
		t.tex.Destroy()
	}
	clear(v.textures)
}
func (d *desktop) focus(id wayland.ID) {
	if d.focused == id {
		return
	}
	if d.focused.Surface != 0 {
		d.comp.Blur(d.focused)
	}
	if id.Surface != 0 {
		d.comp.Focus(id)
	}
	d.focused = id
}
func (d *desktop) bind(v *view, s wayland.Surface) {
	v.id = s.ID
	v.root = s
	v.textures = map[wayland.ID]*texture{}
	d.views[v.id] = v
	v.layers = []wayland.Surface{s}
	v.win.SetOnClose(func() bool {
		if d.single || v.id.Surface == 0 {
			return true
		}
		d.comp.CloseWindow(v.id)
		return false
	})
	v.win.SetOnDraw(func(dc *gogpu.Context) {
		if e := d.draw(dc, v); e != nil {
			d.err = e
			d.app.Quit()
		}
	})
	v.win.SetOnResize(func(w, h int) {
		if v.id.Surface == 0 {
			return
		}
		a, b := logical(v.root)
		if w != a || h != b {
			d.comp.Resize(v.id, w, h)
		}
	})
	sendKey := func(k gpucontext.Key, down bool) {
		if code := evdev.Events[k]; code != 0 {
			d.focus(v.id)
			d.comp.Key(v.id, code, down)
		}
	}
	v.win.SetOnKeyPress(func(k gpucontext.Key, _ gpucontext.Modifiers) { sendKey(k, true) })
	v.win.SetOnKeyRelease(func(k gpucontext.Key, _ gpucontext.Modifiers) { sendKey(k, false) })
	v.win.SetOnPointer(func(e gpucontext.PointerEvent) { d.pointer(v, e) })
	v.win.SetOnScroll(func(e gpucontext.ScrollEvent) {
		if v.hover.Surface == 0 {
			return
		}
		factor := 1.
		if e.DeltaMode == gpucontext.ScrollDeltaLine {
			factor = 10
		} else if e.DeltaMode == gpucontext.ScrollDeltaPage {
			_, height := v.win.Size()
			factor = float64(height)
		}
		for axis, delta := range []float64{e.DeltaY, e.DeltaX} {
			if delta != 0 {
				d.comp.Scroll(v.hover, uint32(axis), delta*factor, int(math.Round(delta*factor*12)))
			}
		}
	})
	if v == d.primary {
		d.app.OnDraw(func(dc *gogpu.Context) {
			if v.id.Surface != 0 {
				if e := d.draw(dc, v); e != nil {
					d.err = e
					d.app.Quit()
				}
			}
		})
	}
}
func (d *desktop) sync() {
	all := d.comp.Surfaces()
	roots := map[wayland.ID]bool{}
	for _, s := range all {
		if s.Role != wayland.Toplevel || s.Generation == 0 {
			continue
		}
		if d.single && s.ID != d.primary.id {
			continue
		}
		roots[s.ID] = true
		v := d.views[s.ID]
		if v == nil {
			if d.primary.id.Surface == 0 {
				v = d.primary
				d.bind(v, s)
				w, h := logical(s)
				v.win.SetSize(w, h)
				v.win.Show()
			} else {
				w, e := d.app.NewWindow(windowConfig(s))
				if e != nil {
					d.err = e
					d.app.Quit()
					return
				}
				v = &view{win: w}
				d.bind(v, s)
			}
		}
		title := s.Title
		if title == "" {
			title = s.AppID
		}
		if v.win.Title() != title {
			v.win.SetTitle(title)
		}
		oldW, oldH := logical(v.root)
		newW, newH := logical(s)
		v.root = s
		if !d.single && (oldW != newW || oldH != newH) {
			actualW, actualH := v.win.Size()
			if newW != actualW || newH != actualH {
				v.win.SetSize(newW, newH)
			}
		}
		v.layers = v.layers[:0]
		for _, layer := range all {
			if layer.Conn != s.Conn || layer.Generation == 0 {
				continue
			}
			if layer.ID == s.ID || (layer.Root == s.Surface && (layer.Role == wayland.Subsurface || layer.Role == wayland.Popup)) {
				v.layers = append(v.layers, layer)
			}
		}
		sort.SliceStable(v.layers, func(i, j int) bool { return v.layers[i].Z < v.layers[j].Z })
	}
	for id, v := range d.views {
		if roots[id] {
			continue
		}
		delete(d.views, id)
		v.release()
		v.id = wayland.ID{}
		v.hover = wayland.ID{}
		if d.focused == id {
			d.focused = wayland.ID{}
		}
		if d.single {
			d.app.Quit()
		} else if v == d.primary {
			v.win.Hide()
		} else {
			v.win.Close()
		}
	}
}
func (t *texture) upload(dc *gogpu.Context, img *image.RGBA) error {
	if img == nil {
		return nil
	}
	if t.tex == nil {
		var err error
		t.tex, err = dc.Renderer().NewTextureFromRGBA(img.Rect.Dx(), img.Rect.Dy(), img.Pix)
		return err
	}
	if img.Rect == image.Rect(0, 0, t.tex.Width(), t.tex.Height()) {
		return t.tex.UpdateData(img.Pix)
	}
	return t.tex.UpdateRegion(img.Rect, img.Pix, gpucontext.ImageDataLayout{})
}

func (d *desktop) draw(dc *gogpu.Context, v *view) error {
	dc.Clear(0, 0, 0, 1)
	w, h := logical(v.root)
	dw, dh := v.win.PhysicalSize()
	sx, sy := float32(dw)/float32(w), float32(dh)/float32(h)
	present := make(map[wayland.ID]bool, len(v.layers))
	for _, s := range v.layers {
		present[s.ID] = true
		t := v.textures[s.ID]
		if t != nil && (t.tex.Width() != s.Width || t.tex.Height() != s.Height) {
			t.tex.Destroy()
			delete(v.textures, s.ID)
			t = nil
		}
		if t == nil {
			t = &texture{}
		}
		if t.generation != s.Generation {
			img, generation := d.comp.FrameSince(s.ID, t.generation)
			// A newer commit needs its own geometry. Keep drawing the previous
			// texture until the next update instead of dropping the layer.
			if generation == s.Generation {
				if err := t.upload(dc, img); err != nil {
					return err
				}
				t.generation = generation
				v.textures[s.ID] = t
			}
		}
		a, b := logical(s)
		if t.tex != nil {
			if e := dc.DrawTextureScaled(t.tex, float32(s.X-v.root.X)*sx, float32(s.Y-v.root.Y)*sy, float32(a)*sx, float32(b)*sy); e != nil {
				return e
			}
		}
	}
	for id, t := range v.textures {
		if !present[id] {
			t.tex.Destroy()
			delete(v.textures, id)
		}
	}
	return nil
}
func (d *desktop) pointer(v *view, e gpucontext.PointerEvent) {
	w, h := v.win.Size()
	if w <= 0 || h <= 0 {
		return
	}
	rw, rh := logical(v.root)
	x, y := e.X*float64(rw)/float64(w), e.Y*float64(rh)/float64(h)
	target := v.root
	for i := len(v.layers) - 1; i >= 0; i-- {
		s := v.layers[i]
		a, b := logical(s)
		p := image.Pt(int(math.Floor(x)), int(math.Floor(y)))
		left, top := s.X-v.root.X, s.Y-v.root.Y
		if p.In(image.Rect(left, top, left+a, top+b)) {
			target = s
			break
		}
	}
	x -= float64(target.X - v.root.X)
	y -= float64(target.Y - v.root.Y)
	if e.Type == gpucontext.PointerLeave || e.Type == gpucontext.PointerCancel {
		if v.hover.Surface != 0 {
			d.comp.PointerLeave(v.hover)
			v.hover = wayland.ID{}
		}
		return
	}
	if v.hover != target.ID {
		if v.hover.Surface != 0 {
			d.comp.PointerLeave(v.hover)
		}
		d.comp.PointerEnter(target.ID, x, y)
		v.hover = target.ID
	}
	switch e.Type {
	case gpucontext.PointerMove:
		d.comp.Pointer(target.ID, x, y, e.DeltaX, e.DeltaY)
	case gpucontext.PointerDown, gpucontext.PointerUp:
		if e.Type == gpucontext.PointerDown {
			d.focus(v.id)
		}
		buttons := map[gpucontext.Button]uint32{gpucontext.ButtonLeft: 0x110, gpucontext.ButtonRight: 0x111, gpucontext.ButtonMiddle: 0x112, gpucontext.ButtonX1: 0x113, gpucontext.ButtonX2: 0x114}
		if b := buttons[e.Button]; b != 0 {
			d.comp.Button(target.ID, b, e.Type == gpucontext.PointerDown)
		}
	}
}
