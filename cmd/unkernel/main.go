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
	"strings"
	"sync"
	"time"

	"unkernel"
	"unkernel/internal/cliassets"
	"unkernel/network"
	"unkernel/network/wisp"
	"unkernel/storage/snapshot"

	"golang.org/x/term"
)

type mounts []unkernel.Mount

func (m *mounts) String() string { return fmt.Sprint([]unkernel.Mount(*m)) }
func (m *mounts) Set(s string) error {
	ro := strings.HasSuffix(s, ":ro")
	if ro {
		s = strings.TrimSuffix(s, ":ro")
	}
	// Match the guest's absolute path, including when the host path has a drive letter.
	i := strings.LastIndex(s, ":/")
	if i <= 0 {
		return errors.New("expected HOST:/GUEST[:ro]")
	}
	*m = append(*m, unkernel.Mount{HostPath: s[:i], GuestPath: s[i+1:], ReadOnly: ro})
	return nil
}
func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) == 0 {
		args = []string{"shell"}
	}
	if args[0] == "version" {
		fmt.Println(unkernel.Release)
		return 0
	}
	mode := args[0]
	if mode != "shell" && mode != "run" {
		fmt.Fprintln(os.Stderr, "usage: unkernel shell [options] | run [options] -- PROGRAM [ARG...] | version")
		if mode == "help" || mode == "-h" || mode == "--help" {
			return 0
		}
		return 2
	}
	fs := flag.NewFlagSet(mode, flag.ContinueOnError)
	var cfg unkernel.Config
	var m mounts
	fs.IntVar(&cfg.MemoryMiB, "memory", 0, "guest RAM in MiB")
	fs.Var(&cfg.GPUMode, "renderer", "guest GPU: auto, virgl, software or off")
	fs.IntVar(&cfg.CPUs, "cpus", 0, "guest vCPUs")
	fs.StringVar(&cfg.DataFile, "disk", "", "persistent sparse ext4 image")
	fs.StringVar(&cfg.DataDir, "disk-dir", "", "persistent directory of disk extents")
	fs.StringVar(&cfg.CacheDir, "cache-dir", "", "compiled kernel cache")
	assetsDir := fs.String("assets-dir", "", "runtime assets directory")
	fs.Var(&m, "mount", "HOST:/GUEST[:ro] (repeatable)")
	restorePath := fs.String("restore", "", "restore a KWSNAP1 snapshot")
	savePath := fs.String("save", "", "save a KWSNAP1 snapshot after the command")
	proxy := fs.String("socks5", "", "outbound SOCKS5 proxy URL")
	wispURL := fs.String("wisp", "", "outbound Wisp WebSocket URL")
	fs.Func("serial", "host serial port path (repeatable)", func(s string) error { cfg.SerialPorts = append(cfg.SerialPorts, s); return nil })
	fs.BoolVar(&cfg.Media.Playback, "audio", false, "enable host audio output")
	fs.BoolVar(&cfg.Media.Microphone, "microphone", false, "enable host microphone input")
	fs.BoolVar(&cfg.Media.Camera, "camera", false, "enable host camera")
	fs.BoolVar(&cfg.WASI, "wasi", false, "execute WASI binaries in the guest")
	netMode := fs.String("net", "direct", "direct or off")
	user := fs.String("user", "", "guest user")
	dir := fs.String("cwd", "", "guest working directory")
	verbose := fs.Bool("console", false, "write boot console to stderr")
	if err := fs.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	command := fs.Args()
	if mode == "run" && len(command) == 0 {
		fmt.Fprintln(os.Stderr, "run requires a program")
		return 2
	}
	if mode == "shell" && len(command) != 0 {
		fmt.Fprintln(os.Stderr, "shell takes no positional arguments")
		return 2
	}
	switch *netMode {
	case "direct":
		cfg.Network = &network.Config{Mode: network.Direct}
	case "off":
	default:
		fmt.Fprintln(os.Stderr, "--net must be direct or off")
		return 2
	}
	if *proxy != "" {
		if *netMode == "off" {
			fmt.Fprintln(os.Stderr, "--socks5 requires networking")
			return 2
		}
		cfg.Network = &network.Config{Mode: network.SOCKS5, ProxyURL: *proxy}
	}
	if *wispURL != "" {
		if *proxy != "" || *netMode == "off" {
			fmt.Fprintln(os.Stderr, "--wisp requires networking and conflicts with --socks5")
			return 2
		}
		c, e := wisp.New(*wispURL)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			return 2
		}
		defer c.Close()
		cfg.Network = &network.Config{Transport: c, RemoteDNS: true}
	}
	if *restorePath != "" {
		b, e := os.ReadFile(*restorePath)
		if e == nil {
			cfg.Restore, e = snapshot.Decode(b)
		}
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			return 1
		}
	}
	cfg.Mounts = m
	cfg.KernelErrors = os.Stderr
	if *verbose {
		cfg.Console = os.Stderr
	}
	if mode == "shell" {
		command = []string{"/bin/sh", "-l"}
	}
	bundle, err := cliassets.Bundle(*assetsDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cfg.Assets = bundle
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	vm, err := unkernel.Open(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer vm.Close()
	fd := int(os.Stdin.Fd())
	interactive := mode == "shell" && term.IsTerminal(fd) && term.IsTerminal(int(os.Stdout.Fd()))
	cmd := unkernel.Command{Path: command[0], Args: command[1:], User: *user, Dir: *dir, PTY: interactive, Term: os.Getenv("TERM")}
	if interactive {
		if w, h, e := term.GetSize(fd); e == nil {
			cmd.Cols, cmd.Rows = uint16(w), uint16(h)
		}
	}
	proc, err := vm.Spawn(ctx, cmd)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer proc.Close()
	if interactive {
		old, e := term.MakeRaw(fd)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			return 1
		}
		defer term.Restore(fd, old)
		stop := make(chan struct{})
		defer close(stop)
		go watchSize(fd, proc, stop)
	}
	go func() { _, _ = io.Copy(proc.Stdin, os.Stdin); _ = proc.Stdin.Close() }()
	var output sync.WaitGroup
	for _, s := range []struct {
		dst io.Writer
		src io.Reader
	}{{os.Stdout, proc.Stdout}, {os.Stderr, proc.Stderr}} {
		output.Go(func() { _, _ = io.Copy(s.dst, s.src) })
	}
	exit, err := proc.Wait()
	output.Wait()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if cfg.DataFile != "" || cfg.DataDir != "" {
		if e := vm.Sync(ctx); e != nil {
			fmt.Fprintln(os.Stderr, e)
			return 1
		}
	}
	if *savePath != "" {
		s, e := vm.Snapshot(ctx)
		if e == nil {
			e = saveSnapshot(*savePath, s)
		}
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			return 1
		}
	}
	return exit.ExitCode
}

func watchSize(fd int, p *unkernel.Process, stop <-chan struct{}) {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	lastW, lastH := 0, 0
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			w, h, err := term.GetSize(fd)
			if err == nil && (w != lastW || h != lastH) {
				if p.Resize(uint16(w), uint16(h)) != nil {
					return
				}
				lastW, lastH = w, h
			}
		}
	}
}

func saveSnapshot(path string, s *snapshot.Image) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".unkernel-snapshot-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	e = s.Encode(f)
	if e == nil {
		e = f.Sync()
	}
	e = errors.Join(e, f.Close())
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}
