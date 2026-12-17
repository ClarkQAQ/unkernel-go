package virtgpu_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"unkernel"
	"unkernel/internal/testassets"
)

func TestAlpineVirgl(t *testing.T) {
	if os.Getenv("UNKERNEL_GPU_HARDWARE") != "1" {
		t.Skip("set UNKERNEL_GPU_HARDWARE=1 for a native GPU")
	}
	bundle := testassets.Bundle(t)
	dir := t.TempDir()
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-ldflags=-s -w", "-o", filepath.Join(dir, "render"), "testdata/render.go")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if b, e := build.CombinedOutput(); e != nil {
		t.Fatalf("guest fixture: %v: %s", e, b)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	vm, e := unkernel.Open(ctx, unkernel.Config{Assets: bundle, GL: true, MemoryMiB: 192, Mounts: []unkernel.Mount{{HostPath: dir, GuestPath: "/fixture", ReadOnly: true}}})
	if e != nil {
		t.Fatal(e)
	}
	defer vm.Close()
	res, e := vm.Exec(ctx, unkernel.Command{Path: "/fixture/render", User: "user"}, nil)
	if e != nil || res.ExitCode != 0 || !bytes.Contains(res.Stdout, []byte("virgl DRM clear verified")) {
		t.Fatalf("Alpine virgl: %v (exit %d) %s %s", e, res.ExitCode, res.Stdout, res.Stderr)
	}
}
