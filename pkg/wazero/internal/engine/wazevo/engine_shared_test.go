package wazevo

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tetratelabs/wazero/internal/filecache"
	"github.com/tetratelabs/wazero/internal/wasm"
)

type countingCache struct {
	filecache.Cache
	reads, writes atomic.Int32
	fail          atomic.Bool
}

func (c *countingCache) Get(key filecache.Key) (io.ReadCloser, bool, error) {
	c.reads.Add(1)
	return c.Cache.Get(key)
}

func (c *countingCache) Add(key filecache.Key, src io.Reader) error {
	c.writes.Add(1)
	if c.fail.Load() {
		return errors.New("cache write failed")
	}
	return c.Cache.Add(key, src)
}

func TestCompileShared(t *testing.T) {
	ctx := t.Context()
	cache := &countingCache{Cache: filecache.New(t.TempDir())}
	e := NewEngine(ctx, 0, cache).(*engine)
	defer e.Close()
	m := &wasm.Module{
		TypeSection:      []wasm.FunctionType{{}},
		FunctionSection:  []wasm.Index{0},
		CodeSection:      []wasm.Code{{Body: []byte{wasm.OpcodeEnd}}},
		ImportTableCount: 1,
	}
	// Failure cannot leave an unowned compiled module or a stranded waiter.
	cache.fail.Store(true)
	if err := e.CompileModule(ctx, m, nil, false); err == nil || e.CompiledModuleCount() != 0 {
		t.Fatal("failed publication retained a module")
	}
	cache.fail.Store(false)
	const callers = 16
	for pass := int32(1); pass <= 2; pass++ {
		var wg sync.WaitGroup
		for range callers {
			wg.Go(func() {
				if err := e.CompileModule(ctx, m, nil, false); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		cm := e.compiledModules[m.ID]
		if cm == nil || cm.refCount != callers || len(e.compiling) != 0 || len(cm.entryPreambles) != 0 {
			t.Fatalf("bad cache state after pass %d", pass)
		}
		if cache.reads.Load() != pass+1 || cache.writes.Load() != 2 {
			t.Fatalf("got %d cache reads and %d writes", cache.reads.Load(), cache.writes.Load())
		}
		// A Go client can still use the same module, including after a disk hit.
		me, err := e.NewModuleEngine(m, &wasm.ModuleInstance{Source: m})
		if err != nil {
			t.Fatal(err)
		}
		for range callers {
			wg.Go(func() {
				if me.NewFunction(0).(*callEngine).preambleExecutable == nil {
					t.Error("missing lazy Go entry")
				}
			})
		}
		wg.Wait()
		for range callers {
			e.DeleteCompiledModule(m)
		}
		if e.CompiledModuleCount() != 0 || len(e.sortedCompiledModules) != 0 {
			t.Fatal("last close did not release the module")
		}
	}
}

func TestCompileWaitCancellation(t *testing.T) {
	e := NewEngine(t.Context(), 0, nil).(*engine)
	defer e.Close()
	id := wasm.ModuleID{17}
	if leader, err := e.beginCompile(t.Context(), id); !leader || err != nil {
		t.Fatalf("initial compile: %t, %v", leader, err)
	}
	defer e.endCompile(id)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if leader, err := e.beginCompile(ctx, id); leader || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter: %t, %v", leader, err)
	}
}
