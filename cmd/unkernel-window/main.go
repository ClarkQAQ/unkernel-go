//go:build nofakecgo || cgo || windows

// Command unkernel-window runs an Alpine Wayland desktop in a single window.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"unkernel"
	"unkernel/assets"
	"unkernel/desktop/wayland"
	"unkernel/desktop/waylandwindow"
	"unkernel/internal/cliassets"
	"unkernel/network"
)

func main() {
	cfg, err := parseConfig(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, cfg, waylandwindow.RunSingle); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func parseConfig(args []string) (unkernel.Config, error) {
	var cfg unkernel.Config
	cfg.KernelErrors = os.Stderr
	cfg.Wayland = &wayland.Config{}
	fs := flag.NewFlagSet("unkernel-window", flag.ContinueOnError)
	fs.Var(&cfg.GPUMode, "renderer", "guest GPU: auto, virgl, software or off")
	fs.IntVar(&cfg.Wayland.Width, "width", 1280, "desktop width")
	fs.IntVar(&cfg.Wayland.Height, "height", 800, "desktop height")
	fs.IntVar(&cfg.MemoryMiB, "memory", 2048, "guest RAM in MiB")
	fs.IntVar(&cfg.CPUs, "cpus", 1, "guest vCPUs")
	fs.StringVar(&cfg.DataFile, "disk", "", "persistent sparse ext4 image")
	fs.StringVar(&cfg.DataDir, "disk-dir", "", "persistent directory of disk extents")
	fs.StringVar(&cfg.CacheDir, "cache-dir", "", "compiled kernel cache")
	assetsDir := fs.String("assets-dir", "", "window runtime assets directory")
	netMode := fs.String("net", "direct", "direct or off")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if fs.NArg() != 0 {
		return cfg, errors.New("unkernel-window takes no positional arguments")
	}
	if cfg.Wayland.Width <= 0 || cfg.Wayland.Height <= 0 || cfg.MemoryMiB <= 0 || cfg.CPUs <= 0 {
		return cfg, errors.New("width, height, memory and cpus must be positive")
	}
	if cfg.DataFile != "" && cfg.DataDir != "" {
		return cfg, errors.New("choose one of --disk and --disk-dir")
	}
	switch *netMode {
	case "direct":
		cfg.Network = &network.Config{Mode: network.Direct}
	case "off":
	default:
		return cfg, errors.New("--net must be direct or off")
	}
	bundle, err := cliassets.Bundle(*assetsDir)
	if err != nil {
		return cfg, err
	}
	bundle.Distro = assets.File(filepath.Join(filepath.Dir(bundle.Distro.Path()), "window.erofs"))
	cfg.Assets = bundle
	return cfg, nil
}

type presenter func(context.Context, *wayland.Compositor, int, int) error

func run(ctx context.Context, cfg unkernel.Config, show presenter) error {
	retry, err := runWindow(ctx, cfg, show)
	if retry && (cfg.GPUMode == "" || cfg.GPUMode == unkernel.GPUAuto) && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "unkernel-window: %v, falling back to software\n", err)
		cfg.GPUMode = unkernel.GPUSoftware
		_, err = runWindow(ctx, cfg, show)
	}
	return err
}

func runWindow(ctx context.Context, cfg unkernel.Config, show presenter) (bool, error) {
	// Keep the guest alive through shutdown so an interrupt can still flush the disk.
	lifetime := context.WithoutCancel(ctx)
	vm, err := unkernel.Open(lifetime, cfg)
	if err != nil {
		return false, err
	}
	started := false
	err = session(ctx, vm, func(window context.Context) error {
		started = true
		return show(window, vm.Wayland, cfg.Wayland.Width, cfg.Wayland.Height)
	})
	if cfg.DataFile != "" || cfg.DataDir != "" {
		flush, cancel := context.WithTimeout(lifetime, 30*time.Second)
		defer cancel()
		err = errors.Join(err, vm.Sync(flush))
	}
	return vm.GL != nil && !started && err != nil, errors.Join(err, vm.Close())
}

func waitGPU(ctx context.Context, c *wayland.Compositor) error {
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		for _, s := range c.Surfaces() {
			if s.Role == wayland.Toplevel && s.AppID == "labwc" && s.Generation > 0 {
				if !s.GPU {
					return errors.New("labwc did not submit a GPU buffer")
				}
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return errors.New("timed out waiting for a labwc GPU frame")
		case <-c.Done():
			return errors.New("Wayland closed before first GPU frame")
		case <-c.Updates():
		}
	}
}

func session(ctx context.Context, vm *unkernel.VM, present func(context.Context) error) error {
	cmd := unkernel.Command{Path: "/usr/local/bin/window-session", User: "user"}
	if vm.GL != nil {
		name, err := vm.GL.Name(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "unkernel-window: virgl (%s), labwc GLES2\n", name)
		cmd.Args = []string{"virgl"}
	} else {
		fmt.Fprintln(os.Stderr, "unkernel-window: software, labwc Pixman")
	}
	p, err := vm.Spawn(context.WithoutCancel(ctx), cmd)
	if err != nil {
		return err
	}
	defer p.Close()
	go io.Copy(os.Stdout, p.Stdout)
	go io.Copy(os.Stderr, p.Stderr)
	window, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		exit, err := p.Wait()
		interrupted := ctx.Err() != nil && exit.ExitCode == 128+int(syscall.SIGTERM)
		if err == nil && exit.ExitCode != 0 && !interrupted {
			err = fmt.Errorf("desktop exited %d", exit.ExitCode)
		}
		done <- err
		cancel()
	}()
	if vm.GL != nil {
		err = waitGPU(window, vm.Wayland)
		if err != nil {
			err = fmt.Errorf("virgl startup: %w", err)
		}
	}
	if err == nil {
		err = present(window)
	}
	select {
	case exit := <-done:
		return errors.Join(err, exit)
	default:
	}
	shutdown, stop := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
	defer stop()
	cmd.Args = []string{"stop"}
	result, stopErr := vm.Exec(shutdown, cmd, nil)
	if stopErr != nil || result.ExitCode != 0 {
		// The shell may still be starting when the host window is closed.
		closing := false
		for _, surface := range vm.Wayland.Surfaces() {
			if surface.Role == wayland.Toplevel {
				closing = vm.Wayland.CloseWindow(surface.ID) == nil
				break
			}
		}
		if !closing {
			p.Signal("TERM")
		}
	}
	select {
	case exit := <-done:
		return errors.Join(err, exit)
	case <-shutdown.Done():
		return errors.Join(err, shutdown.Err(), p.Signal("TERM"))
	}
}
