//go:build nofakecgo || cgo || windows

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	"unkernel"
	"unkernel/desktop"
	"unkernel/desktop/alpine"
	"unkernel/desktop/display"
	"unkernel/desktop/vulkan"
	"unkernel/desktop/wayland"
	"unkernel/desktop/waylandwindow"
	"unkernel/internal/cliassets"
	"unkernel/network"
)

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
func run() error {
	var cfg unkernel.Config
	var size display.Size
	var nativeWayland bool
	flag.BoolVar(&nativeWayland, "wayland", false, "present guest Wayland applications in native windows")
	flag.IntVar(&size.Width, "width", 800, "framebuffer width")
	flag.IntVar(&size.Height, "height", 600, "framebuffer height")
	flag.StringVar(&cfg.DataFile, "disk", "", "persistent root disk")
	flag.Var(&cfg.GPUMode, "renderer", "guest GPU: auto, virgl, software or off")
	flag.BoolVar(&cfg.GL, "gl", false, "enable guest accelerated OpenGL")
	flag.BoolVar(&cfg.GPU, "gpu", false, "enable guest DRM/KMS")
	flag.BoolVar(&cfg.Video, "video", false, "enable hardware video decode")
	flag.BoolVar(&cfg.Media.Playback, "audio", false, "enable audio playback")
	assetsDir := flag.String("assets-dir", "", "runtime assets directory")
	flag.Parse()
	cmd := flag.Args()
	if nativeWayland {
		if len(cmd) == 0 {
			return errors.New("--wayland requires a guest Wayland application command")
		}
		cfg.Wayland = &wayland.Config{Width: size.Width, Height: size.Height}
		cmd = append([]string{"/bin/sh", "-ec", `mkdir -p -m 700 /run/user/0; export XDG_RUNTIME_DIR=/run/user/0; exec /usr/lib/kw/bin/wland "$@"`, "wland"}, cmd...)
	}
	if len(cmd) == 0 {
		cmd = []string{"/usr/bin/glimmer"}
	}
	cfg.Display = &size
	cfg.KernelErrors = os.Stderr
	cfg.Network = &network.Config{Mode: network.Direct}
	cfg.SharedMemory = true
	bundle, err := cliassets.Bundle(*assetsDir)
	if err != nil {
		return err
	}
	cfg.Assets = bundle
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	vm, e := unkernel.Open(ctx, cfg)
	if e != nil {
		return e
	}
	defer vm.Close()
	if e = alpine.Install(ctx, vm); e != nil {
		return e
	}
	gpu, e := vulkan.Listen(ctx, vm)
	if e != nil {
		return e
	}
	defer gpu.Close()
	p, e := vm.Spawn(ctx, unkernel.Command{Path: cmd[0], Args: cmd[1:], User: "root"})
	if e != nil {
		return e
	}
	defer p.Close()
	done := make(chan error, 1)
	window, closeWindow := context.WithCancel(ctx)
	defer closeWindow()
	go io.Copy(os.Stdout, p.Stdout)
	go io.Copy(os.Stderr, p.Stderr)
	go func() {
		r, e := p.Wait()
		if e == nil && r.ExitCode != 0 {
			e = fmt.Errorf("guest exited %d", r.ExitCode)
		}
		done <- e
		closeWindow()
	}()
	if nativeWayland {
		e = waylandwindow.Run(window, vm.Wayland)
	} else {
		e = desktop.Run(window, vm.Display)
	}
	select {
	case pe := <-done:
		e = errors.Join(e, pe)
	default:
	}
	if cfg.DataFile != "" && ctx.Err() == nil {
		e = errors.Join(e, vm.Sync(ctx))
	}
	return e
}
