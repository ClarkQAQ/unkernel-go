// Package unkernel runs the unkernel Linux kernel and aarch64 userland in Go.
package unkernel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"

	"unkernel/assets"
	"unkernel/desktop/display"
	"unkernel/desktop/virgl"
	"unkernel/desktop/virtgpu"
	"unkernel/desktop/wayland"
	"unkernel/device/bluetooth"
	"unkernel/device/media"
	"unkernel/device/serial"
	"unkernel/device/usb"
	"unkernel/guest/hostcmd"
	"unkernel/guest/shm"
	"unkernel/internal/guestwasi"
	"unkernel/internal/host"
	"unkernel/internal/kernel"
	"unkernel/internal/mounts"
	"unkernel/internal/tty"
	"unkernel/internal/video"
	"unkernel/internal/vsock"
	"unkernel/network"
	"unkernel/storage/disk"
	"unkernel/storage/snapshot"
)

const Release = assets.Release

type Mount struct {
	HostPath  string
	GuestPath string
	ReadOnly  bool
}

type Config struct {
	// GPUMode defaults to auto. With no mode set, GL requests VirGL and GPU alone requests 2D.
	GPUMode      GPUMode
	GL           bool
	Wayland      *wayland.Config
	GPU          bool
	Video        bool
	Bluetooth    *bluetooth.Device
	Display      *display.Size
	WASI         bool
	SharedMemory bool
	Media        media.Config
	SerialPorts  []string
	// USB is owned by the VM after Open succeeds. Ports can be attached while the VM is running.
	USB       *usb.Controller
	Commands  map[string]hostcmd.Handler
	Restore   *snapshot.Image
	MemoryMiB int
	CPUs      int
	// CacheDir stores compiled kernel code. Empty selects the user's cache directory.
	CacheDir string
	// Assets supplies the kernel, root image and optional desktop assets.
	Assets assets.Bundle
	// Kernel and Distro override the selected kernel and root image.
	Kernel  []byte
	Distro  disk.Device
	Cmdline string
	// DataFile and DataDir open or initialize an ext4 overlay from the kernel's disk template.
	DataFile string
	DataDir  string
	// Extra disks follow the distro and optional data disk. The caller owns these and Distro.
	Disks        []disk.Device
	Mounts       []Mount
	Network      *network.Config
	Console      io.Writer
	KernelErrors io.Writer
}

type Command = tty.Options
type Process = tty.Process
type Result = tty.Result

type VM struct {
	GL               *virgl.Renderer
	sessionMu        sync.Mutex
	sessions         map[string]terminal
	commandMu        sync.Mutex
	commands         *hostcmd.Server
	Wayland          *wayland.Compositor
	GPU              *virtgpu.Device
	Bluetooth        *bluetooth.Device
	Display          *display.Device
	SHM              *shm.Device
	Media            *media.Devices
	USB              *usb.Controller
	serial           *serial.Controller
	disks            host.Block
	assets           assets.Bundle
	distroFromAssets bool
	nic              *host.NIC
	mountMu          sync.Mutex
	machine          *kernel.VM
	sockets          *vsock.Host
	mounts           *mounts.Server
	resources        []io.Closer
	closed           sync.Once
	done             chan struct{}
	code             int
	err              error
}

func openData(cfg Config, wasm []byte) (disk.Device, error) {
	if cfg.DataDir != "" && cfg.DataFile != "" {
		return nil, errors.New("choose one of DataFile and DataDir")
	}
	var path string
	var open func(string) (disk.Device, error)
	var create func(string, io.Reader) (disk.Device, error)
	switch {
	case cfg.DataDir != "":
		path, open, create = cfg.DataDir, disk.OpenDirectory, disk.CreateDirectory
	case cfg.DataFile != "":
		path, open, create = cfg.DataFile, func(p string) (disk.Device, error) { return disk.OpenFile(p, false) }, disk.CreateFile
	default:
		return nil, nil
	}
	if _, err := os.Stat(path); err == nil {
		d, e := open(path)
		if cfg.DataDir == "" || cfg.Restore != nil || !errors.Is(e, os.ErrNotExist) {
			return d, e
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if cfg.Restore != nil {
		return nil, fmt.Errorf("snapshot data disk %q: %w", path, os.ErrNotExist)
	}
	template, err := kernel.Section(wasm, "unkernel.datadisk")
	if err != nil {
		return nil, err
	}
	return create(path, bytes.NewReader(template))
}

func openVM(ctx context.Context, cfg Config, mode GPUMode) (_ *VM, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Restore != nil {
		if cfg.MemoryMiB == 0 {
			cfg.MemoryMiB = int(cfg.Restore.MemoryBytes >> 20)
		}
		if cfg.CPUs == 0 {
			cfg.CPUs = cfg.Restore.CPUs
		}
		if cfg.Display == nil && cfg.Restore.Devices["display"] != nil {
			cfg.Display = &display.Size{}
		}
	}
	wasm := cfg.Kernel
	if wasm == nil {
		wasm, err = cfg.Assets.ReadKernel(cfg.CPUs > 1)
		if err != nil {
			return nil, fmt.Errorf("load kernel for %d vCPU(s): %w", max(1, cfg.CPUs), err)
		}
	}
	if cfg.CacheDir == "" {
		if dir, e := os.UserCacheDir(); e == nil {
			cfg.CacheDir = filepath.Join(dir, "unkernel", "wasm")
		}
	}
	vm := &VM{assets: cfg.Assets, sessions: map[string]terminal{}, sockets: vsock.New(nil), done: make(chan struct{})}
	defer func() {
		if err != nil {
			if vm.machine != nil {
				_ = vm.Close()
			} else {
				_ = vm.release()
			}
		}
	}()
	root := cfg.Distro
	if root == nil {
		if path := cfg.Assets.Distro.Path(); path != "" {
			root, err = disk.OpenFile(path, true)
			if err != nil {
				return nil, fmt.Errorf("open distro image: %w", err)
			}
			vm.resources = append(vm.resources, root)
		} else {
			image, e := cfg.Assets.Distro.Read()
			if e != nil {
				return nil, fmt.Errorf("read distro image: %w", e)
			}
			root = disk.ReadOnlyBytes(image)
		}
	}
	if !root.ReadOnly() {
		return nil, errors.New("distro disk must be read-only")
	}
	block := host.Block{root}
	d, err := openData(cfg, wasm)
	if err != nil {
		return nil, fmt.Errorf("data disk: %w", err)
	}
	if d != nil {
		vm.resources = append(vm.resources, d)
		block = append(block, d)
	}
	block = append(block, cfg.Disks...)
	if len(block) > 16 {
		return nil, errors.New("kernel supports at most 16 disks")
	}
	for _, drive := range block {
		if drive == nil {
			return nil, errors.New("nil disk")
		}
	}
	vm.disks = block
	vm.distroFromAssets = cfg.Distro == nil
	devices := []kernel.Device{block, vm.sockets}
	if cfg.Network != nil {
		nic, e := host.NewNIC(*cfg.Network)
		if e != nil {
			return nil, e
		}
		vm.nic = nic
		devices = append(devices, nic)
		vm.resources = append(vm.resources, nic)
	}
	if mode != GPUOff && cfg.Display == nil {
		cfg.Display = &display.Size{}
		if cfg.Wayland != nil {
			cfg.Display.Width, cfg.Display.Height = cfg.Wayland.Width, cfg.Wayland.Height
		}
	}
	if cfg.Display != nil {
		vm.Display = display.New(*cfg.Display)
		devices = append(devices, vm.Display)
		vm.resources = append(vm.resources, vm.Display)
	}
	if mode == GPUVirgl || mode == GPUAuto {
		vm.GL, err = virgl.NewWithCache(ctx, cfg.Assets.Virgl, cfg.CacheDir)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errGPUStartup, err)
		}
		vm.resources = append(vm.resources, vm.GL)
		name, e := vm.GL.Name(ctx)
		if e != nil {
			return nil, fmt.Errorf("%w: %w", errGPUStartup, e)
		}
		if !hardwareRenderer(name) {
			return nil, fmt.Errorf("%w: virgl needs hardware GL, got %q", errGPUStartup, name)
		}
	}
	if mode != GPUOff {
		vm.GPU = virtgpu.New(vm.Display)
		devices = append(devices, vm.GPU)
		vm.resources = append(vm.resources, vm.GPU)
		if vm.GL != nil {
			if err = vm.GPU.SetRenderer(vm.GL); err != nil {
				return nil, err
			}
			if cfg.GL {
				l, e := vm.sockets.Listen(1019)
				if e != nil {
					return nil, e
				}
				vm.resources = append(vm.resources, vm.GL.Listen(l))
			}
		}
	}
	if cfg.Video {
		listener, e := vm.sockets.Listen(1024)
		if e != nil {
			return nil, e
		}
		vm.resources = append(vm.resources, video.Serve(listener))
	}
	if cfg.Bluetooth != nil || cfg.Restore != nil && cfg.Restore.Devices["bluetooth"] != nil && string(cfg.Restore.Devices["bluetooth"]) != "null" {
		vm.Bluetooth = cfg.Bluetooth
		if vm.Bluetooth == nil {
			vm.Bluetooth = bluetooth.New()
		}
		devices = append(devices, vm.Bluetooth)
		vm.resources = append(vm.resources, vm.Bluetooth)
	}
	if cfg.WASI {
		w, e := guestwasi.Serve(vm.sockets)
		if e != nil {
			return nil, e
		}
		vm.resources = append(vm.resources, w)
	}
	if cfg.SharedMemory || cfg.Wayland != nil {
		vm.SHM = shm.New()
		devices = append(devices, vm.SHM)
		vm.resources = append(vm.resources, vm.SHM)
	}
	if cfg.Wayland != nil {
		l, e := vm.sockets.Listen(wayland.Port)
		if e != nil {
			return nil, e
		}
		wcfg := *cfg.Wayland
		if vm.GL != nil && wcfg.ResolveGPU == nil && wcfg.ReadGPU == nil {
			wcfg.GPUKind |= 1
			wcfg.ReadGPU = vm.GL.ReadWayland
		}
		vm.Wayland, e = wayland.Serve(ctx, l, vm.SHM, wcfg, cfg.Assets.Wayland)
		if e != nil {
			l.Close()
			return nil, e
		}
		vm.resources = append(vm.resources, vm.Wayland)
	}
	if cfg.Media.Playback || cfg.Media.Microphone || cfg.Media.Camera {
		vm.Media = media.New(cfg.Media)
		devices = append(devices, vm.Media)
		vm.resources = append(vm.resources, vm.Media)
	}
	if cfg.USB != nil || cfg.Restore != nil && cfg.Restore.Devices["usb"] != nil && string(cfg.Restore.Devices["usb"]) != "null" {
		vm.USB = cfg.USB
		if vm.USB == nil {
			var state struct{ Ports int }
			if err = json.Unmarshal(cfg.Restore.Devices["usb"], &state); err != nil {
				return nil, err
			}
			if vm.USB, err = usb.New(state.Ports); err != nil {
				return nil, err
			}
		}
		devices = append(devices, vm.USB)
		vm.resources = append(vm.resources, vm.USB)
	}
	if len(cfg.SerialPorts) == 0 && cfg.Restore != nil {
		if raw := cfg.Restore.Devices["serial"]; raw != nil && string(raw) != "null" {
			var state serial.State
			if err = json.Unmarshal(raw, &state); err != nil {
				return nil, err
			}
			if state.Ports < 1 || state.Ports > 4 {
				return nil, errors.New("invalid snapshot serial ports")
			}
			cfg.SerialPorts = make([]string, state.Ports)
		}
	}
	if len(cfg.SerialPorts) > 0 {
		ser, e := serial.New(cfg.SerialPorts)
		if e != nil {
			return nil, e
		}
		vm.serial = ser
		devices = append(devices, ser)
		vm.resources = append(vm.resources, ser)
	}
	vm.mounts, err = mounts.New(vm.sockets)
	if err != nil {
		return nil, err
	}
	if cfg.Restore != nil {
		if err = vm.prepareRestore(cfg.Restore, cfg.Mounts); err != nil {
			return nil, err
		}
	}
	cmdListener, err := vm.sockets.Listen(1020)
	if err != nil {
		return nil, err
	}
	vm.commands, err = hostcmd.Serve(cmdListener, cfg.Commands)
	if err != nil {
		cmdListener.Close()
		return nil, err
	}
	vm.resources = append(vm.resources, vm.commands)
	m, err := kernel.Start(ctx, kernel.Config{Restore: cfg.Restore, Wasm: wasm, Cmdline: cfg.Cmdline, MemoryMiB: cfg.MemoryMiB, CPUs: cfg.CPUs, CacheDir: cfg.CacheDir, Stdout: cfg.Console, Stderr: cfg.KernelErrors, Devices: devices})
	if err != nil {
		return nil, err
	}
	vm.machine = m
	go func() {
		vm.code, vm.err = m.Wait()
		vm.err = errors.Join(vm.err, vm.release())
		close(vm.done)
	}()
	if vm.GPU != nil && cfg.Restore == nil && cfg.Distro == nil {
		if err = vm.setupGPU(ctx, cfg.GL); err != nil {
			return nil, fmt.Errorf("%w: %w", errGPUStartup, err)
		}
	}
	if len(cfg.Commands) != 0 || cfg.Restore != nil {
		if err = vm.syncCommands(ctx); err != nil {
			return nil, err
		}
	}
	if vm.GL != nil && cfg.GL {
		r, e := vm.Exec(ctx, Command{Path: "/usr/bin/kwbox", Args: []string{"vtest", "bridge", "--link", "vsock:2:1019", "--daemon"}, User: "root"}, nil)
		if e != nil {
			return nil, e
		}
		if r.ExitCode != 0 {
			return nil, fmt.Errorf("start virgl bridge: %s", r.Stderr)
		}
	}
	if cfg.Network != nil && cfg.Network.Tunnel != nil {
		script := network.GuestTunnelSetup(cfg.Network.Tunnel)
		r, e := vm.Exec(ctx, Command{Path: "/bin/sh", Args: []string{"-ec", script}, User: "root"}, nil)
		if e != nil {
			return nil, e
		}
		if r.ExitCode != 0 {
			return nil, fmt.Errorf("configure guest tunnel: %s", r.Stderr)
		}
	}
	for _, m := range cfg.Mounts {
		if cfg.Restore != nil && vm.mounts.Mounted(m.GuestPath) {
			continue
		}
		if err = vm.Mount(ctx, m); err != nil {
			return nil, err
		}
	}
	return vm, nil
}

// Assets returns the asset bundle supplied to Open.
func (vm *VM) Assets() assets.Bundle { return vm.assets }

func (vm *VM) release() error {
	if vm.mounts != nil {
		vm.mounts.Close()
	}
	if vm.sockets != nil {
		vm.sockets.Close()
	}
	var err error
	for i := len(vm.resources) - 1; i >= 0; i-- {
		err = errors.Join(err, vm.resources[i].Close())
	}
	return err
}

// SetCommands replaces the guest-visible host commands. In-flight calls keep their handlers.
func (vm *VM) SetCommands(ctx context.Context, commands map[string]hostcmd.Handler) error {
	vm.commandMu.Lock()
	defer vm.commandMu.Unlock()
	old, e := vm.commands.Replace(commands)
	if e != nil {
		return e
	}
	if e = vm.syncCommands(ctx); e != nil {
		vm.commands.Replace(old)
		return e
	}
	return nil
}
func (vm *VM) syncCommands(ctx context.Context) error {
	r, e := vm.Exec(ctx, Command{Path: "/usr/bin/kwbox", Args: append([]string{"cmd", "sync"}, vm.commands.Names()...), User: "root"}, nil)
	if e != nil {
		return e
	}
	if r.ExitCode != 0 {
		return fmt.Errorf("register host commands: %s", r.Stderr)
	}
	return nil
}

func (vm *VM) Exec(ctx context.Context, cmd Command, stdin []byte) (Result, error) {
	return tty.Exec(ctx, vm.sockets, cmd, stdin)
}
func (vm *VM) Spawn(ctx context.Context, cmd Command) (*Process, error) {
	return vm.track(tty.Spawn(ctx, vm.sockets, cmd))
}
func (vm *VM) Mount(ctx context.Context, m Mount) error {
	vm.mountMu.Lock()
	defer vm.mountMu.Unlock()
	return vm.mounts.Mount(ctx, m.HostPath, m.GuestPath, m.ReadOnly)
}
func (vm *VM) Unmount(ctx context.Context, path string) error {
	vm.mountMu.Lock()
	defer vm.mountMu.Unlock()
	return vm.mounts.Unmount(ctx, path)
}
func (vm *VM) DialVsock(ctx context.Context, port uint32) (net.Conn, error) {
	return vm.sockets.Dial(ctx, port)
}
func (vm *VM) ListenVsock(port uint32) (net.Listener, error) { return vm.sockets.Listen(port) }
func (vm *VM) Write(p []byte) (int, error)                   { return vm.machine.Write(p) }
func (vm *VM) Resize(cols, rows uint16)                      { vm.machine.Resize(cols, rows) }
func (vm *VM) Wait() (int, error)                            { <-vm.done; return vm.code, vm.err }

// Sync asks Linux to flush its filesystems, including the writable root.
func (vm *VM) Sync(ctx context.Context) error {
	r, err := vm.Exec(ctx, Command{Path: "/bin/sync", User: "root"}, nil)
	if err != nil {
		return err
	}
	if r.ExitCode != 0 {
		return fmt.Errorf("sync exited %d: %s", r.ExitCode, r.Stderr)
	}
	return nil
}

// Close stops the vCPUs and releases owned devices. For durable guest writes call Sync first.
func (vm *VM) Close() error {
	vm.closed.Do(func() { _ = vm.machine.Close() })
	_, err := vm.Wait()
	return err
}

// DialGuest opens a TCP connection to a port on the guest loopback interface.
func (vm *VM) DialGuest(ctx context.Context, port uint16) (net.Conn, error) {
	return tty.ConnectGuest(ctx, vm.sockets, port)
}

// Attach resumes a detachable terminal session, optionally replaying buffered output.
func (vm *VM) Attach(ctx context.Context, id string, cols, rows uint16, replay bool) (*Process, error) {
	if cols == 0 || rows == 0 {
		for _, s := range vm.Sessions() {
			if s.ID == id {
				if cols == 0 {
					cols = s.Cols
				}
				if rows == 0 {
					rows = s.Rows
				}
				break
			}
		}
	}
	return vm.track(tty.Attach(ctx, vm.sockets, id, cols, rows, replay))
}

func (vm *VM) JITStats() (compiled, failed uint64) { return vm.machine.JITStats() }
