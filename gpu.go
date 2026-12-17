package unkernel

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"unkernel/desktop/virtgpu"
	"unkernel/internal/tty"
)

// GPUMode selects the guest's graphics device. The zero value is automatic.
type GPUMode string

const (
	GPUAuto     GPUMode = "auto"
	GPUVirgl    GPUMode = "virgl"
	GPUSoftware GPUMode = "software"
	GPUOff      GPUMode = "off"
)

func (m GPUMode) String() string {
	if m == "" {
		return string(GPUAuto)
	}
	return string(m)
}

func (m *GPUMode) Set(s string) error {
	switch mode := GPUMode(s); mode {
	case GPUAuto, GPUVirgl, GPUSoftware, GPUOff:
		*m = mode
		return nil
	}
	return fmt.Errorf("unknown renderer %q, expected auto, virgl, software or off", s)
}

func (cfg Config) gpuMode() (GPUMode, error) {
	if cfg.GPUMode == "" {
		switch {
		case cfg.GL:
			return GPUVirgl, nil
		case cfg.GPU:
			return GPUSoftware, nil
		}
	}
	var mode GPUMode
	if err := mode.Set(cfg.GPUMode.String()); err != nil {
		return "", err
	}
	if cfg.Restore == nil || mode != GPUAuto {
		return mode, nil
	}
	raw, ok := cfg.Restore.Devices["gpu"]
	if !ok {
		return GPUOff, nil
	}
	gl, err := virtgpu.SnapshotUsesVirgl(raw)
	if err != nil {
		return "", err
	}
	if gl {
		return GPUVirgl, nil
	}
	return GPUSoftware, nil
}

func hardwareRenderer(name string) bool {
	lower := strings.ToLower(name)
	for _, s := range []string{"llvmpipe", "softpipe", "swrast", "swiftshader", "lavapipe", "software rasterizer", "software renderer", "gdi generic", "basic render driver"} {
		if strings.Contains(lower, s) {
			return false
		}
	}
	return strings.TrimSpace(name) != ""
}

var errGPUStartup = errors.New("GPU initialization failed")

// Open starts a VM. The context controls its lifetime. In auto mode a GPU
// startup failure retries with a 2D-only device before returning the VM.
func Open(ctx context.Context, cfg Config) (*VM, error) {
	mode, err := cfg.gpuMode()
	if err != nil {
		return nil, err
	}
	vm, err := openVM(ctx, cfg, mode)
	if mode != GPUAuto || !errors.Is(err, errGPUStartup) || ctx.Err() != nil {
		return vm, err
	}
	if cfg.KernelErrors != nil {
		fmt.Fprintf(cfg.KernelErrors, "%v, falling back to software\n", err)
	}
	return openVM(ctx, cfg, GPUSoftware)
}

// The window image already carries a Wayland-enabled Mesa build. Other
// Alpine guests use the surfaceless build, unpacked into tmpfs for this boot.
func (vm *VM) setupGPU(ctx context.Context, legacyGL bool) error {
	const detect = `status=/sys/class/drm/card0-Virtual-1/status
if [ -w "$status" ]; then echo detect > "$status"; fi
cat /usr/lib/kw-distro`
	image, err := vm.Exec(ctx, Command{Path: "/bin/sh", Args: []string{"-c", detect}, User: "root"}, nil)
	if err != nil || vm.GL == nil {
		return err
	}
	var input io.Reader
	var install string
	switch strings.TrimSpace(string(image.Stdout)) {
	case "alpinewindow":
		install = "ln -s /usr/lib/kw/virgl lib"
	case "alpine":
		compressed, err := vm.assets.Mesa.Read()
		if err != nil {
			if legacyGL {
				// Config.GL also supports raw DRM clients without a Mesa asset.
				return nil
			}
			return fmt.Errorf("load Mesa: %w", err)
		}
		z, err := gzip.NewReader(bytes.NewReader(compressed))
		if err != nil {
			return fmt.Errorf("open Mesa: %w", err)
		}
		defer z.Close()
		input = z
		install = "tar -x; cat >/dev/null; ln -s usr/lib/kw/virgl lib"
	default:
		// Other distributions provide their own userspace graphics stack.
		return nil
	}
	script := `test -c /dev/dri/renderD128
mkdir /run/kw-gpu
cd /run/kw-gpu
` + install + `
for file in libEGL.so.1 libGLESv2.so.2 libgbm.so.1 libgallium-*.so; do test -s lib/$file; done
path=/etc/ld-musl-aarch64.path
if grep -qs '^/run/kw-gpu/lib:' "$path"; then exit 0; fi
if [ ! -e "$path" ]; then
    echo '/lib:/usr/local/lib:/usr/lib' > "$path"
fi
{ echo /run/kw-gpu/lib; cat "$path"; } > musl.path
mount -o bind "$PWD/musl.path" "$path"`
	r, err := tty.ExecReader(ctx, vm.sockets, Command{Path: "/bin/sh", Args: []string{"-ec", script}, User: "root"}, input)
	if err != nil {
		return fmt.Errorf("install Mesa: %w", err)
	}
	if r.ExitCode != 0 {
		return fmt.Errorf("install Mesa exited %d: %s", r.ExitCode, strings.TrimSpace(string(r.Stderr)))
	}
	return nil
}
