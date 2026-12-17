// The benchmark worker exchanges a ready marker and JSON timings with compare.mjs.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"unkernel"
	"unkernel/assets"
	"unkernel/network"
	"unkernel/storage/disk"
)

type workload struct{ Name, Script, Want string }

func run() error {
	var jobs []workload
	if err := json.NewDecoder(os.Stdin).Decode(&jobs); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cfg := unkernel.Config{
		Assets:    assets.Directory(os.Getenv("BENCH_ASSETS_DIR")),
		CacheDir:  os.Getenv("BENCH_CACHE"),
		MemoryMiB: 256,
	}
	browser := os.Getenv("BENCH_BROWSER")
	user := "root"
	if browser != "" {
		user = "user"
		cfg.Assets.Distro = assets.File(filepath.Join(os.Getenv("BENCH_ASSETS_DIR"), "window.erofs"))
		cfg.MemoryMiB = 2048
	}
	if path := os.Getenv("BENCH_DISK"); path != "" {
		d, err := disk.OpenFile(path, false)
		if err != nil {
			return err
		}
		defer d.Close()
		cfg.Disks = []disk.Device{d}
		cfg.Network = &network.Config{HostLoopback: true}
	}
	vm, err := unkernel.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer vm.Close()
	run := func(script string) (string, error) {
		r, err := vm.Exec(ctx, unkernel.Command{Path: "/bin/sh", Args: []string{"-c", script}, User: user}, nil)
		if err != nil {
			return "", err
		}
		if r.ExitCode != 0 {
			if browser != "" {
				return "", fmt.Errorf("%s guest exit %d: %s\n%s", browser, r.ExitCode, r.Stdout, r.Stderr)
			}
			return "", fmt.Errorf("guest exit %d: %s", r.ExitCode, r.Stderr)
		}
		return strings.TrimSpace(string(r.Stdout)), nil
	}
	v, err := run("cat /etc/alpine-release")
	if err != nil {
		return err
	}
	if v != "3.24.4" {
		return fmt.Errorf("unexpected Alpine version %q", v)
	}
	fmt.Println("READY")
	values := map[string]any{}
	for _, j := range jobs {
		start := time.Now()
		got, err := run(j.Script)
		if err != nil {
			return err
		}
		if j.Name == browser {
			values["events"] = got
		} else if got != j.Want {
			return fmt.Errorf("%s produced %q, expected %q", j.Name, got, j.Want)
		}
		values[j.Name] = float64(time.Since(start)) / 1e6
	}
	good, bad := vm.JITStats()
	values["jitCompiled"] = float64(good)
	values["jitFailed"] = float64(bad)
	return json.NewEncoder(os.Stdout).Encode(values)
}
func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Printf("go version %s %s/%s\n", runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
