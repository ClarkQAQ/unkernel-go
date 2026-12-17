//go:build nofakecgo || cgo || windows

package main

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"unkernel"
)

// Markers must reach the outer surface, including nested compositing and transport.
//
//go:embed testdata/browser.html
var browserPage string

//go:embed testdata/webgl.html
var webglPage string

func hasColor(img *image.RGBA, rgb uint32) bool {
	if img == nil {
		return false
	}
	for y := 64; y < img.Rect.Dy()-64; y += 32 {
		for x := 64; x < img.Rect.Dx()-64; x += 32 {
			p := img.RGBAAt(x, y)
			if uint32(p.R)<<16|uint32(p.G)<<8|uint32(p.B) == rgb {
				return true
			}
		}
	}
	return false
}

func TestWindowBrowser(t *testing.T) {
	browser := os.Getenv("UNKERNEL_TEST_BROWSER")
	if browser == "" {
		t.Skip("set UNKERNEL_TEST_BROWSER to test a browser in the window image")
	}
	if browser != "firefox" && browser != "epiphany" {
		t.Fatal("unknown browser")
	}
	testBrowser(t, browser, false)
}

func TestWindowWebGL(t *testing.T) {
	requireWindowGPU(t)
	testBrowser(t, "firefox", true)
}

func testBrowser(t *testing.T, browser string, webgl bool) {
	t.Helper()
	page := browserPage
	if webgl {
		page = webglPage
	}
	args := "env MOZ_ENABLE_WAYLAND=1 firefox --width 1024 --height 640"
	cfg := windowConfig(t)
	cfg.CacheDir = os.Getenv("BENCH_CACHE")
	vm, err := unkernel.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if webgl && vm.GL == nil {
		t.Fatal("Firefox WebGL test requires the hardware renderer")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	err = session(ctx, vm, func(ctx context.Context) error {
		c := vm.Wayland
		id := waitDesktop(t, ctx, c)
		if err := c.Focus(id); err != nil {
			return err
		}
		guestShell(t, ctx, vm, `
runtime=/run/user/$(id -u)
until test -s "$runtime/window-session"; do sleep .05; done
cat > /tmp/bench.html <<'PAGE'
`+page+`
PAGE`)
		if browser == "epiphany" {
			guestShell(t, ctx, vm, "GSETTINGS_BACKEND=keyfile gsettings set org.gnome.Epiphany ask-for-default false")
			args = "env GSETTINGS_BACKEND=keyfile WEBKIT_DISABLE_DMABUF_RENDERER=1 WEBKIT_DISABLE_COMPOSITING_MODE=1 GSK_RENDERER=cairo epiphany"
		}
		cmd := unkernel.Command{User: "user", Path: "/bin/sh", Args: []string{"-ec", sessionEnv + `
export LANG=zh_CN.UTF-8 LANGUAGE=zh_CN
export DBUS_SESSION_BUS_ADDRESS="$(tr '\0' '\n' < /proc/$pid/environ | sed -n 's/^DBUS_SESSION_BUS_ADDRESS=//p')"
wlrctl toplevel waitfor && echo mapped &
exec ` + args + " file:///tmp/bench.html"}}
		start := time.Now()
		p, err := vm.Spawn(ctx, cmd)
		if err != nil {
			return err
		}
		defer p.Close()
		go io.Copy(os.Stderr, p.Stderr)
		mapped := make(chan time.Duration, 1)
		go func() {
			scan := bufio.NewScanner(p.Stdout)
			for scan.Scan() {
				if scan.Text() == "mapped" {
					mapped <- time.Since(start)
				}
			}
		}()
		exit := make(chan error, 1)
		go func() {
			r, e := p.Wait()
			exit <- fmt.Errorf("%s exit %d signal %d (%v)", browser, r.ExitCode, r.Signal, e)
		}()
		waitColor := func(rgb uint32) error {
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case when := <-mapped:
					t.Log(browser, "mapped", when)
				case e := <-exit:
					return e
				case <-c.Updates():
					frame := c.Frame(id)
					if webgl && hasColor(frame, 0xe64923) {
						return errors.New("Firefox WebGL drawing or readback failed")
					}
					if hasColor(frame, rgb) {
						return nil
					}
				}
			}
		}
		if webgl {
			return waitColor(0x33cc66)
		}
		if err := waitColor(0x36d794); err != nil {
			return err
		}
		t.Log(browser, "paint", time.Since(start))
		x, y := float64(cfg.Wayland.Width/2), float64(cfg.Wayland.Height/2)
		click := time.Now()
		if err := errors.Join(c.PointerEnter(id, x, y), c.Pointer(id, x, y, 0, 0), c.Button(id, 0x110, true), c.Button(id, 0x110, false)); err != nil {
			return err
		}
		if err := waitColor(0xe63794); err != nil {
			return err
		}
		t.Log(browser, "interactive", time.Since(start), "click", time.Since(click))
		scroll := time.Now()
		if err := c.Scroll(id, 0, 24, 120); err != nil {
			return err
		}
		if err := waitColor(0x2960db); err != nil {
			return err
		}
		t.Log(browser, "scroll", time.Since(scroll))
		compiled, failed := vm.JITStats()
		if failed != 0 {
			t.Fatalf("JIT failures: %d", failed)
		}
		t.Log(browser, "JIT blocks", compiled, strings.TrimSpace(guestShell(t, ctx, vm, sessionEnv+"wlrctl toplevel list; grep MemAvailable /proc/meminfo")))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
