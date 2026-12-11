// Command unkernel-precompile builds release caches for the machine running it.
package main

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"unkernel"
	"unkernel/assets"
	"unkernel/internal/cliassets"
	"unkernel/internal/kernel"
)

func run() error {
	dir := flag.String("cache", "", "target cache directory (supply this directory as Config.CacheDir)")
	smp := flag.Bool("smp", false, "compile the optional SMP kernel")
	boot := flag.Bool("boot", false, "also compile the JIT blocks used while booting Alpine")
	assetsDir := flag.String("assets-dir", "", "runtime assets directory")
	flag.Parse()
	if *dir == "" {
		return fmt.Errorf("specify -cache")
	}
	bundle, err := cliassets.Bundle(*assetsDir)
	if err != nil {
		return err
	}
	wasm, err := bundle.ReadKernel(*smp)
	if err != nil {
		return fmt.Errorf("load kernel: %w", err)
	}
	entry, err := kernel.Precompile(context.Background(), wasm, *dir)
	if err != nil {
		return err
	}
	if *boot {
		cpus := 1
		if *smp {
			cpus = 2
		}
		// Boot-generated blocks vary with scheduling. A second boot also reuses and verifies the cache.
		for range 2 {
			if err := warmAlpine(*dir, cpus, bundle, wasm); err != nil {
				return err
			}
		}
	}
	f, err := os.Open(filepath.Join(*dir, entry))
	if err != nil {
		return err
	}
	defer f.Close()
	digest := sha256.New()
	if _, err = io.Copy(digest, f); err != nil {
		return err
	}
	fmt.Printf("%s %s/%s %s kernel-sha256=%x\n%x  %s\n", assets.Release, runtime.GOOS, runtime.GOARCH, runtime.Version(), sha256.Sum256(wasm), digest.Sum(nil), filepath.ToSlash(entry))
	return nil
}
func warmAlpine(dir string, cpus int, bundle assets.Bundle, wasm []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	vm, err := unkernel.Open(ctx, unkernel.Config{Assets: bundle, Kernel: wasm, CacheDir: dir, MemoryMiB: 256, CPUs: cpus})
	if err != nil {
		return err
	}
	defer vm.Close()
	r, err := vm.Exec(ctx, unkernel.Command{Path: "/bin/cat", Args: []string{"/etc/alpine-release"}, User: "root"}, nil)
	if err != nil {
		return err
	}
	if r.ExitCode != 0 || len(r.Stdout) == 0 {
		return fmt.Errorf("Alpine preparation failed: %s", r.Stderr)
	}
	return nil
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
