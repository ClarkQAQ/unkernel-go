package wayland_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"unkernel"
	"unkernel/desktop/alpine"
	"unkernel/desktop/wayland"
	"unkernel/internal/testassets"
)

func TestGuestWaylandSHMAndKeyboard(t *testing.T) {
	bundle := testassets.Bundle(t)
	fixture := testassets.Fixture(t, "wland-fixture.gz")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	z, e := gzip.NewReader(bytes.NewReader(fixture))
	if e != nil {
		t.Fatal(e)
	}
	b, e := io.ReadAll(z)
	z.Close()
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(dir, "client"), b, 0755); e != nil {
		t.Fatal(e)
	}
	vm, e := unkernel.Open(ctx, unkernel.Config{Assets: bundle, MemoryMiB: 192, Wayland: &wayland.Config{Width: 800, Height: 600}, Mounts: []unkernel.Mount{{HostPath: dir, GuestPath: "/mnt/test", ReadOnly: true}}})
	if e != nil {
		t.Fatal(e)
	}
	defer vm.Close()
	if e = alpine.Install(ctx, vm); e != nil {
		t.Fatal(e)
	}
	p, e := vm.Spawn(ctx, unkernel.Command{Path: "/bin/sh", Args: []string{"-ec", "mkdir -p -m 700 /run/user/0; export XDG_RUNTIME_DIR=/run/user/0; exec /usr/lib/kw/bin/wland /mnt/test/client term"}, User: "root"})
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	go io.Copy(io.Discard, p.Stdout)
	go io.Copy(io.Discard, p.Stderr)
	c := vm.Wayland
	var root wayland.Surface
	for root.Surface == 0 {
		for _, s := range c.Surfaces() {
			if s.Role == wayland.Toplevel && s.Generation > 0 {
				root = s
				break
			}
		}
		if root.Surface != 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-c.Done():
			t.Fatal("compositor closed")
		case <-c.Updates():
		}
	}
	img := c.Frame(root.ID)
	if img == nil || img.Rect.Empty() || bytes.Equal(img.Pix, make([]byte, len(img.Pix))) {
		t.Fatal("missing kwshm pixels")
	}
	if e = c.PointerEnter(root.ID, 20, 20); e != nil {
		t.Fatal(e)
	}
	if e = c.Focus(root.ID); e != nil {
		t.Fatal(e)
	}
	// The fixture's terminal exits only after the guest receives "exit" + Enter.
	for _, k := range []uint32{18, 45, 23, 20, 28} {
		for _, down := range []bool{true, false} {
			if e = c.Key(root.ID, k, down); e != nil {
				t.Fatal(e)
			}
		}
	}
	exit, e := p.Wait()
	if e != nil || exit.ExitCode != 0 {
		t.Fatalf("terminal exit %v: %v", exit, e)
	}
}
