package unkernel_test

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"

	"unkernel"
	"unkernel/assets"
	"unkernel/internal/testassets"
)

func TestGuestGPUModes(t *testing.T) {
	for _, mode := range []unkernel.GPUMode{unkernel.GPUAuto, unkernel.GPUSoftware, unkernel.GPUOff} {
		t.Run(mode.String(), func(t *testing.T) {
			cfg := unkernel.Config{Assets: testassets.Bundle(t), GPUMode: mode, MemoryMiB: 128}
			cfg.Assets.Virgl = assets.File(filepath.Join(t.TempDir(), "missing.wasm"))
			v, err := unkernel.Open(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			hasGPU := mode != unkernel.GPUOff
			check := func(vm *unkernel.VM) {
				t.Helper()
				r := shell(t, vm, "test -c /dev/dri/card0 && test -c /dev/dri/renderD128 && test -e /sys/class/drm/renderD128")
				if vm.GL != nil || (vm.GPU != nil) != hasGPU || (r.ExitCode == 0) != hasGPU {
					t.Fatalf("GPU=%v GL=%v guest=%+v", vm.GPU != nil, vm.GL != nil, r)
				}
			}
			check(v)
			cfg.Restore, err = v.Snapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err = v.Close(); err != nil {
				t.Fatal(err)
			}
			cfg.GPUMode = unkernel.GPUAuto
			check(open(t, cfg))
		})
	}
}

func TestGuestSystemMesa(t *testing.T) {
	if os.Getenv("UNKERNEL_GPU_HARDWARE") != "1" {
		t.Skip("set UNKERNEL_GPU_HARDWARE=1 for a native GPU")
	}
	z, err := gzip.NewReader(bytes.NewReader(testassets.Fixture(t, "gles-check.gz")))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	program, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	cfg := unkernel.Config{MemoryMiB: 192}
	check := func(vm *unkernel.VM) {
		t.Helper()
		if vm.GL == nil || vm.GPU == nil {
			t.Fatal("default mode did not enable hardware rendering")
		}
		// No display server, environment, launcher, or desktop installer.
		cmd := unkernel.Command{User: "user", Path: "/bin/sh", Args: []string{"-ec", `
test -w /dev/dri/renderD128
cat > /tmp/check-gles
chmod +x /tmp/check-gles
exec env -i /tmp/check-gles`}}
		r, err := vm.Exec(t.Context(), cmd, program)
		if err != nil || r.ExitCode != 0 || !bytes.Contains(r.Stdout, []byte("16 GLES pixels verified")) {
			t.Fatalf("GLES: %v (exit %d) %s %s", err, r.ExitCode, r.Stdout, r.Stderr)
		}
		t.Logf("%s", r.Stdout)
	}
	v := open(t, cfg)
	check(v)
	cfg.Restore, err = v.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = v.Close(); err != nil {
		t.Fatal(err)
	}
	check(open(t, cfg))
}

func TestMissingMesa(t *testing.T) {
	if os.Getenv("UNKERNEL_GPU_HARDWARE") != "1" {
		t.Skip("set UNKERNEL_GPU_HARDWARE=1 for a native GPU")
	}
	cfg := unkernel.Config{Assets: testassets.Bundle(t), MemoryMiB: 128, DataDir: filepath.Join(t.TempDir(), "disk")}
	cfg.Assets.Mesa = assets.Bytes([]byte("not a Mesa archive"))
	cfg.GPUMode = unkernel.GPUVirgl
	if v, err := unkernel.Open(t.Context(), cfg); err == nil {
		v.Close()
		t.Fatal("forced virgl accepted broken Mesa")
	}
	cfg.GPUMode = unkernel.GPUAuto
	v, err := unkernel.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	r := shell(t, v, "test -e /dev/dri/card0 && test ! -e /run/kw-gpu")
	if r.ExitCode != 0 || v.GL != nil || v.GPU == nil {
		t.Fatalf("expected basic DRM after fallback: %+v", r)
	}
}

func TestMesaDiskSwitch(t *testing.T) {
	if os.Getenv("UNKERNEL_GPU_HARDWARE") != "1" {
		t.Skip("set UNKERNEL_GPU_HARDWARE=1 for a native GPU")
	}
	cfg := unkernel.Config{MemoryMiB: 192, DataDir: filepath.Join(t.TempDir(), "disk")}
	boot := func(mode unkernel.GPUMode, command string) {
		t.Helper()
		cfg.GPUMode = mode
		vm := open(t, cfg)
		r := shell(t, vm, "set -e; path=/etc/ld-musl-aarch64.path; "+command)
		if r.ExitCode != 0 {
			t.Fatalf("%s: %d %s %s", mode, r.ExitCode, r.Stdout, r.Stderr)
		}
		if err := vm.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := vm.Close(); err != nil {
			t.Fatal(err)
		}
	}
	boot(unkernel.GPUOff, `echo '/opt/lib:/lib:/usr/lib' > "$path"`)
	boot(unkernel.GPUAuto, `
test -s /run/kw-gpu/lib/libEGL.so.1
test "$(head -n1 "$path")" = /run/kw-gpu/lib
test "$(tail -n1 "$path")" = /opt/lib:/lib:/usr/lib`)
	boot(unkernel.GPUSoftware, `
test ! -e /run/kw-gpu
test "$(cat "$path")" = /opt/lib:/lib:/usr/lib`)
}
