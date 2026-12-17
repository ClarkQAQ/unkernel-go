//go:build nofakecgo || cgo || windows

package main

import (
	"context"
	"errors"
	"image"
	"slices"
	"testing"
	"time"

	"unkernel/desktop/wayland"
)

// Follow the left edge of the foot background through the nested compositor.
func measureDrag(t *testing.T, ctx context.Context, c *wayland.Compositor, id wayland.ID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	wait := func(ready func(*image.RGBA) bool) {
		t.Helper()
		for {
			if img := c.Frame(id); img != nil && ready(img) {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal("terminal drag: ", ctx.Err())
			case <-c.Updates():
			}
		}
	}
	background := func(img *image.RGBA, x, y int) bool {
		px := img.RGBAAt(x, y)
		return px.R == 0x10 && px.G == 0x1b && px.B == 0x2c
	}
	var left, top, x, y int
	wait(func(img *image.RGBA) bool {
		x, y = img.Rect.Dx()/2-72, img.Rect.Dy()/2
		if !background(img, x, y) {
			return false
		}
		left, top = x, y
		for left > 0 && background(img, left-1, y) {
			left--
		}
		for top > 0 && background(img, x, top-1) {
			top--
		}
		return left > 32 && top > 32 && x-left > 120
	})
	px, py := float64(x), float64(top-14)
	if err := errors.Join(c.PointerEnter(id, px, py), c.Pointer(id, px, py, 0, 0), c.Button(id, 0x110, true)); err != nil {
		t.Fatal(err)
	}
	defer c.Button(id, 0x110, false)
	const steps = 12
	var samples [steps]time.Duration
	start := time.Now()
	for i := range samples {
		dx := 12
		if i >= steps/2 {
			dx = -dx
		}
		px += float64(dx)
		since := time.Now()
		if err := c.Pointer(id, px, py, float64(dx), 0); err != nil {
			t.Fatal(err)
		}
		wait(func(img *image.RGBA) bool {
			if background(img, left+dx/2, y) != (dx < 0) {
				return false
			}
			for left > 0 && background(img, left-1, y) {
				left--
			}
			for left < x && !background(img, left, y) {
				left++
			}
			return left < x
		})
		samples[i] = time.Since(since)
	}
	elapsed := time.Since(start)
	slices.Sort(samples[:])
	t.Logf("drag %s dragFPS %.2f", (samples[steps/2-1]+samples[steps/2])/2, steps/elapsed.Seconds())
}
