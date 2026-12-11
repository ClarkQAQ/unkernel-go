package kernel_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"unkernel/internal/host"
	"unkernel/internal/kernel"
	"unkernel/internal/testassets"
	"unkernel/storage/disk"
)

type console struct {
	sync.Mutex
	log   bytes.Buffer
	ready chan struct{}
	once  sync.Once
}

func (c *console) Write(b []byte) (int, error) {
	c.Lock()
	defer c.Unlock()
	n, e := c.log.Write(b)
	if bytes.Contains(c.log.Bytes(), []byte("⇒")) {
		c.once.Do(func() { close(c.ready) })
	}
	return n, e
}
func TestBootAndPoweroff(t *testing.T)    { checkBoot(t, 1) }
func TestSMPBootAndPoweroff(t *testing.T) { checkBoot(t, 2) }

func checkBoot(t *testing.T, cpus int) {
	t.Helper()
	if testing.Short() {
		t.Skip("boots Alpine")
	}
	bundle := testassets.Bundle(t)
	wasm, err := bundle.ReadKernel(cpus > 1)
	if err != nil {
		t.Fatal(err)
	}
	distro, err := bundle.Distro.Read()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	out := &console{ready: make(chan struct{})}
	vm, err := kernel.Start(ctx, kernel.Config{Wasm: wasm, CPUs: cpus, MemoryMiB: 256, Stdout: out, CacheDir: t.TempDir(), Devices: []kernel.Device{host.Block{disk.ReadOnlyBytes(distro)}}})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-out.ready:
		}
		io.WriteString(vm, `sleep 0.1; printf '\nBOOT=%s:%s\n' "$(cat /etc/alpine-release)" "$(nproc)"; seq 5000 | sort -nr | head -1; poweroff -f`+"\n")
	}()
	code, err := vm.Wait()
	log := out.log.String()
	if err != nil || code != 0 || !strings.Contains(log, fmt.Sprintf("BOOT=3.24.4:%d", cpus)) || !strings.Contains(log, "5000\r\n") {
		t.Fatalf("exit %d: %v\n%s", code, err, log)
	}
	good, bad := vm.JITStats()
	if good == 0 || bad > 0 {
		t.Fatalf("JIT compiled=%d failed=%d\n%s", good, bad, log)
	}
	t.Logf("JIT compiled=%d failed=%d", good, bad)
}

func TestCloseIdleSMP(t *testing.T) {
	if testing.Short() {
		t.Skip("boots Alpine")
	}
	bundle := testassets.Bundle(t)
	wasm, e := bundle.ReadKernel(true)
	if e != nil {
		t.Fatal(e)
	}
	distro, e := bundle.Distro.Read()
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	out := &console{ready: make(chan struct{})}
	vm, e := kernel.Start(ctx, kernel.Config{Wasm: wasm, CPUs: 2, MemoryMiB: 128, Stdout: out, Devices: []kernel.Device{host.Block{disk.ReadOnlyBytes(distro)}}})
	if e != nil {
		t.Fatal(e)
	}
	select {
	case <-out.ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The guest brings the other CPU up at its first idle after init.
	time.Sleep(250 * time.Millisecond)
	done := make(chan struct{})
	go func() { vm.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("idle secondary CPU did not stop")
	}
}
