package kernel

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

type engine struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	cache    wazero.CompilationCache
	shared   bool
}

func (e engine) close(ctx context.Context) {
	if e.rt != nil {
		e.rt.Close(ctx)
	}
	if e.cache != nil {
		e.cache.Close(ctx)
	}
}

func compileKernel(ctx context.Context, wasm []byte, cpus int, cacheDir string) (e engine, err error) {
	shared, smp, imports, yield, err := inspectImports(wasm)
	if err != nil {
		return e, err
	}
	if cpus > 1 && (!smp || !shared) {
		return e, errors.New("multiple vCPUs require an SMP kernel")
	}
	e.shared = shared
	features := api.CoreFeaturesV2 | experimental.CoreFeaturesTailCall | experimental.CoreFeaturesExtendedConst
	if shared {
		features |= experimental.CoreFeaturesThreads
		wasm, err = interruptibleWaits(wasm, imports, yield)
		if err != nil {
			return e, err
		}
	}
	rc := wazero.NewRuntimeConfig().WithCoreFeatures(features)
	if cacheDir != "" {
		// wazero further scopes entries by engine version, OS, architecture, module and CPU features.
		e.cache, err = wazero.NewCompilationCacheWithDir(filepath.Join(cacheDir, runtime.Version()))
		if err != nil {
			return e, err
		}
		rc = rc.WithCompilationCache(e.cache)
	}
	e.rt = wazero.NewRuntimeWithConfig(ctx, rc)
	e.compiled, err = e.rt.CompileModule(experimental.WithCompilationWorkers(ctx, runtime.GOMAXPROCS(0)), wasm)
	if err != nil {
		e.close(context.Background())
		return engine{}, fmt.Errorf("compile kernel: %w", err)
	}
	if len(e.compiled.ImportedMemories()) != 1 {
		e.close(context.Background())
		return engine{}, errors.New("kernel must import one memory")
	}
	return e, nil
}

// Precompile places native kernel code in the same cache used by Start.
// A release can ship this directory to hosts with the same toolchain and CPU features.
func Precompile(ctx context.Context, wasm []byte, cacheDir string) (string, error) {
	if cacheDir == "" {
		return "", errors.New("empty compilation cache directory")
	}
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(cacheDir, ".compile-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	e, err := compileKernel(ctx, wasm, 1, stage)
	if err != nil {
		return "", err
	}
	e.close(ctx)
	var native string
	err = filepath.WalkDir(stage, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if native != "" {
			return errors.New("unexpected additional compiler cache file")
		}
		native = path
		return nil
	})
	if err != nil {
		return "", err
	}
	if native == "" {
		return "", errors.New("native kernel compilation is unavailable on this host")
	}
	rel, err := filepath.Rel(stage, native)
	if err != nil {
		return "", err
	}
	target := filepath.Join(cacheDir, rel)
	if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return "", err
	}
	if err = os.Rename(native, target); err != nil {
		return "", err
	}
	return rel, nil
}
