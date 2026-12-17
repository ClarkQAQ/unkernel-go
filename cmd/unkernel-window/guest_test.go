//go:build nofakecgo || cgo || windows

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"unkernel"
	"unkernel/assets"
	"unkernel/desktop/wayland"
	"unkernel/internal/testassets"
)

func windowConfig(t *testing.T, args ...string) unkernel.Config {
	t.Helper()
	if testing.Short() {
		t.Skip("boots the window guest")
	}
	dir := testassets.Dir(t)
	if _, err := os.Stat(filepath.Join(dir, "window.erofs")); os.IsNotExist(err) {
		t.Skip("build assets --profile window")
	}
	if renderer := os.Getenv("UNKERNEL_TEST_RENDERER"); renderer != "" {
		args = append(args, "--renderer", renderer)
	}
	cfg, err := parseConfig(append([]string{"--assets-dir", dir, "--net", "off"}, args...))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func guestShell(t *testing.T, ctx context.Context, vm *unkernel.VM, command string) string {
	t.Helper()
	r, err := vm.Exec(ctx, unkernel.Command{User: "user", Path: "/bin/sh", Args: []string{"-ec", command}}, nil)
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("%s: %v (exit %d) %s", command, err, r.ExitCode, r.Stderr)
	}
	return string(r.Stdout)
}

func TestWindowStorage(t *testing.T) {
	for _, mode := range []string{"temporary", "disk", "disk-dir"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"--cpus", "1", "--memory", "256"}
			if mode != "temporary" {
				args = append(args, "--"+mode, filepath.Join(t.TempDir(), "data"))
			}
			cfg := windowConfig(t, args...)
			for i := range 2 {
				vm, err := unkernel.Open(t.Context(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer vm.Close()
				if i == 0 {
					guestShell(t, t.Context(), vm, "echo saved > ~/marker")
					if err := vm.Sync(t.Context()); err != nil {
						t.Fatal(err)
					}
				} else {
					content := guestShell(t, t.Context(), vm, "if test -f ~/marker; then cat ~/marker; fi")
					if (content == "saved\n") != (mode != "temporary") {
						t.Fatalf("unexpected marker after restart: %q", content)
					}
				}
				if err := vm.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

const sessionEnv = `
export XDG_RUNTIME_DIR=/run/user/$(id -u)
read -r WAYLAND_DISPLAY pid < "$XDG_RUNTIME_DIR/window-session"
export WAYLAND_DISPLAY
`

func requireWindowGPU(t *testing.T) {
	t.Helper()
	mode := os.Getenv("UNKERNEL_TEST_RENDERER")
	if mode != "virgl" && (os.Getenv("UNKERNEL_GPU_HARDWARE") != "1" || mode == "off" || mode == "software") {
		t.Skip("set UNKERNEL_GPU_HARDWARE=1 to check desktop GPU acceleration")
	}
}

func TestWindowGPU(t *testing.T) {
	requireWindowGPU(t)
	cfg := windowConfig(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	vm, err := unkernel.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if vm.GL == nil || vm.GPU == nil {
		t.Fatal("no hardware-backed GPU")
	}
	err = session(ctx, vm, func(ctx context.Context) error {
		drm := guestShell(t, ctx, vm, `
test -r /dev/dri/renderD128 && test -w /dev/dri/renderD128
test -e /sys/class/drm/card0 && test -e /sys/class/drm/renderD128
drm_info /dev/dri/card0`)
		if !strings.Contains(drm, "Driver: virtio_gpu") || !strings.Contains(drm, "Status: connected") {
			t.Fatalf("DRM discovery failed:\n%s", drm)
		}
		egl := guestShell(t, ctx, vm, `
until test -s "/run/user/$(id -u)/window-session"; do sleep .05; done
`+sessionEnv+`
env -i XDG_RUNTIME_DIR="$XDG_RUNTIME_DIR" WAYLAND_DISPLAY="$WAYLAND_DISPLAY" /usr/bin/eglinfo -B`)
		_, wayland, _ := strings.Cut(egl, "Wayland platform:")
		wayland, _, _ = strings.Cut(wayland, "\n\n")
		if !strings.Contains(wayland, "OpenGL ES profile renderer: virgl (") {
			t.Fatalf("Wayland GPU missing:\n%s", egl)
		}
		t.Log(wayland)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func waitDesktop(t *testing.T, ctx context.Context, c *wayland.Compositor) wayland.ID {
	t.Helper()
	for {
		for _, s := range c.Surfaces() {
			if s.Role == wayland.Toplevel && s.Generation > 0 && s.AppID == "labwc" {
				return s.ID
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-c.Done():
			t.Fatal("compositor closed")
		case <-c.Updates():
		}
	}
}

func TestWindowDesktop(t *testing.T) {
	cfg := windowConfig(t)
	start := time.Now()
	vm, err := unkernel.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	err = session(ctx, vm, func(ctx context.Context) error {
		c := vm.Wayland
		wait := func(what string, ready func() bool) {
			t.Helper()
			for !ready() {
				select {
				case <-ctx.Done():
					t.Fatalf("waiting for %s: %v", what, ctx.Err())
				case <-c.Updates():
				}
			}
			t.Log(what, time.Since(start))
		}
		id := waitDesktop(t, ctx, c)
		t.Log("labwc", time.Since(start))
		const w, h = 1120, 740
		if err := errors.Join(c.Focus(id), c.SetDesktop(w, h), c.Resize(id, w, h)); err != nil {
			return err
		}
		wait("resized desktop and Dock", func() bool {
			img := c.Frame(id)
			if img == nil || img.Rect.Dx() != w || img.Rect.Dy() != h {
				return false
			}
			// The white prompt on the terminal icon appears after the bar maps.
			for y := h - 62; y < h-26; y++ {
				for x := w/2 - 51; x < w/2-13; x++ {
					p := img.RGBAAt(x, y)
					if p.R > 200 && p.G > 200 && p.B > 120 {
						return true
					}
				}
			}
			return false
		})
		apps := func() string {
			t.Helper()
			return guestShell(t, ctx, vm, sessionEnv+"wlrctl toplevel list")
		}
		waitApp := func(app string, since time.Time) {
			t.Helper()
			guestShell(t, ctx, vm, sessionEnv+"wlrctl toplevel waitfor app_id:"+app)
			t.Log(app, time.Since(since))
		}
		if got := apps(); got != "" {
			t.Fatalf("unexpected startup windows: %q", got)
		}
		click := func(x, y float64, button uint32) {
			t.Helper()
			if err := errors.Join(c.PointerEnter(id, x, y), c.Pointer(id, x, y, 0, 0),
				c.Button(id, button, true), c.Button(id, button, false)); err != nil {
				t.Fatal(err)
			}
		}
		press := func(keys ...uint32) {
			t.Helper()
			for _, key := range keys {
				if err := errors.Join(c.Key(id, key, true), c.Key(id, key, false)); err != nil {
					t.Fatal(err)
				}
			}
		}
		first := time.Now()
		click(w/2-32, h-44, 0x110)
		waitApp("foot", first)
		if os.Getenv("UNKERNEL_TEST_RENDERER") != "" {
			measureDrag(t, ctx, c, id)
		}
		click(w/2-32, h-44, 0x110)
		waitTwoTerminals := func(since time.Time) {
			t.Helper()
			waitApp("foot state:inactive", since)
			if got := apps(); strings.Count(got, "foot:") != 2 {
				t.Fatalf("expected two terminals, got %q", got)
			}
		}
		second := time.Now()
		click(w/2-32, h-44, 0x112)
		waitTwoTerminals(second)
		client := strings.TrimSpace(guestShell(t, ctx, vm, "pgrep -nx footclient"))
		// Send "exit" through the nested keyboard to close just the focused shell.
		press(18, 45, 23, 20, 28)
		// Listing during unmap can abort wlrctl. The foreground footclient
		// returns after its own terminal closes.
		guestShell(t, ctx, vm, "while test -d /proc/"+client+"; do sleep .05; done")
		if got := apps(); strings.Count(got, "foot:") != 1 {
			t.Fatalf("expected one terminal, got %q", got)
		}
		// Open the first entry in the labwc desktop menu.
		click(12, 12, 0x111)
		press(108, 28)
		waitTwoTerminals(time.Now())
		if os.Getenv("UNKERNEL_TEST_WINDOW_FIREFOX") != "" {
			now := time.Now()
			click(w/2+32, h-44, 0x110)
			waitApp("firefox", now)
			click(w/2+32, h-44, 0x110)
			click(w/2+32, h-44, 0x112)
			waitApp("firefox state:inactive", time.Now())
			if got := apps(); strings.Count(got, "firefox:") != 2 {
				t.Fatalf("expected two browsers, got %q", got)
			}
			// A lingering browser process keeps the launch lock and blocks a new session.
			guestShell(t, ctx, vm, sessionEnv+`
wlrctl toplevel close app_id:firefox
timeout 30 flock "$XDG_RUNTIME_DIR/firefox.lock" true`)
			if got := apps(); strings.Contains(got, "firefox:") {
				t.Fatalf("Firefox still open after close: %q", got)
			}
			reopen := time.Now()
			click(12, 12, 0x111)
			press(108, 108, 28)
			waitApp("firefox", reopen)
		}
		for _, s := range c.Surfaces() {
			if s.Role == wayland.Toplevel && s.ID != id {
				t.Errorf("unexpected outer toplevel: %+v", s)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMissingVirgl(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cfg := windowConfig(t, "--disk-dir", filepath.Join(t.TempDir(), "saved"))
	cfg.Assets.Virgl = assets.File(filepath.Join(t.TempDir(), "missing.wasm"))
	cfg.GPUMode = unkernel.GPUVirgl
	var presented int
	show := func(ctx context.Context, c *wayland.Compositor, w, h int) error {
		waitDesktop(t, ctx, c)
		presented++
		return nil
	}
	if err := run(ctx, cfg, show); !errors.Is(err, os.ErrNotExist) || presented != 0 {
		t.Fatalf("forced virgl: %v, presentations %d", err, presented)
	}
	cfg.GPUMode = unkernel.GPUAuto
	if err := run(ctx, cfg, show); err != nil || presented != 1 {
		t.Fatalf("automatic fallback: %v, presentations %d", err, presented)
	}
}
