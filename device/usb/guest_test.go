package usb_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"unkernel"
	"unkernel/device/usb"
	"unkernel/internal/testassets"
)

type echoDevice struct {
	mu   sync.Mutex
	data []byte
}

func (*echoDevice) Speed() uint32               { return 3 }
func (*echoDevice) Close() error                { return nil }
func (*echoDevice) Reset(context.Context) error { return nil }
func (d *echoDevice) Transfer(_ context.Context, t *usb.Transfer) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t.Type == 2 {
		if t.Endpoint == 1 {
			d.data = bytes.Clone(t.Data)
			return len(t.Data), nil
		}
		return copy(t.Data, d.data), nil
	}
	if t.Type != 0 {
		return 0, usb.StatusError(-32)
	}
	if t.Setup[1] == 6 {
		switch t.Setup[3] {
		case 1:
			return copy(t.Data, []byte{18, 1, 0, 2, 0, 0, 0, 64, 0x09, 0x12, 1, 0, 0, 1, 0, 0, 0, 1}), nil
		case 2:
			return copy(t.Data, []byte{9, 2, 32, 0, 1, 1, 0, 0x80, 50, 9, 4, 0, 0, 2, 255, 0, 0, 0, 7, 5, 1, 2, 0, 2, 0, 7, 5, 0x81, 2, 0, 2, 0}), nil
		default:
			return 0, usb.StatusError(-32)
		}
	}
	switch t.Setup[1] {
	case 0:
		return copy(t.Data, []byte{0, 0}), nil
	case 5, 9:
		return 0, nil
	case 8:
		return copy(t.Data, []byte{1}), nil
	}
	return 0, usb.StatusError(-32)
}
func TestAlpineUSB(t *testing.T) {
	bundle := testassets.Bundle(t)
	dir := t.TempDir()
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-ldflags=-s -w", "-o", filepath.Join(dir, "loop"), "testdata/loop.go")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if b, e := build.CombinedOutput(); e != nil {
		t.Fatalf("build guest fixture: %v: %s", e, b)
	}
	c, e := usb.New(2)
	if e != nil {
		t.Fatal(e)
	}
	if e = c.Attach(0, &echoDevice{}); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	vm, e := unkernel.Open(ctx, unkernel.Config{Assets: bundle, MemoryMiB: 160, USB: c, Mounts: []unkernel.Mount{{HostPath: dir, GuestPath: "/fixture", ReadOnly: true}}})
	if e != nil {
		t.Fatal(e)
	}
	defer vm.Close()
	cmd := unkernel.Command{Path: "/fixture/loop", User: "root"}
	res, e := vm.Exec(ctx, cmd, nil)
	if e != nil || res.ExitCode != 0 || !bytes.Contains(res.Stdout, []byte("Alpine USB bulk loopback")) {
		diag, _ := vm.Exec(ctx, unkernel.Command{Path: "/bin/sh", Args: []string{"-c", "dmesg | grep -i usb; ls -Rl /dev/bus/usb; ls -l /sys/bus/usb/devices"}, User: "root"}, nil)
		t.Fatalf("guest bulk loopback: %v %d %s %s %s %s", e, res.ExitCode, res.Stdout, res.Stderr, diag.Stdout, diag.Stderr)
	}
}
