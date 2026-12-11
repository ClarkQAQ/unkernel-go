package virtgpu_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"unkernel"
	"unkernel/desktop/display"
	"unkernel/internal/testassets"
)

func TestAlpineKMS(t *testing.T) {
	bundle := testassets.Bundle(t)
	dir := t.TempDir()
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-ldflags=-s -w", "-o", filepath.Join(dir, "kms"), "testdata/kms.go")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if b, e := build.CombinedOutput(); e != nil {
		t.Fatalf("guest fixture: %v: %s", e, b)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	vm, e := unkernel.Open(ctx, unkernel.Config{Assets: bundle, GPU: true, Display: &display.Size{Width: 321, Height: 217}, MemoryMiB: 160, Mounts: []unkernel.Mount{{HostPath: dir, GuestPath: "/fixture"}}})
	if e != nil {
		t.Fatal(e)
	}
	defer vm.Close()
	type result struct {
		r unkernel.Result
		e error
	}
	done := make(chan result, 1)
	go func() {
		r, e := vm.Exec(ctx, unkernel.Command{Path: "/fixture/kms", User: "root"}, nil)
		done <- result{r, e}
	}()
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	var frame *image.NRGBA
	found := false
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case r := <-done:
			if r.e != nil || r.r.ExitCode != 0 || !found || !bytes.Contains(r.r.Stdout, []byte("DRM ready 321x217")) {
				t.Fatalf("KMS frame=%v, err=%v, exit=%d, output=%s %s", found, r.e, r.r.ExitCode, r.r.Stdout, r.r.Stderr)
			}
			return
		case <-ticker.C:
			if found {
				continue
			}
			frame = vm.Display.Frame(frame)
			if frame == nil || frame.Bounds() != image.Rect(0, 0, 321, 217) {
				continue
			}
			if frame.NRGBAAt(1, 1) != (color.NRGBA{0x12, 0x34, 0x56, 255}) || frame.NRGBAAt(12, 15) != (color.NRGBA{0x87, 0x65, 0x43, 255}) {
				continue
			}
			found = true
			if e := os.WriteFile(filepath.Join(dir, "release"), nil, 0644); e != nil {
				t.Fatal(e)
			}
		}
	}
}
