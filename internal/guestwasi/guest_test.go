package guestwasi_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"unkernel"
	"unkernel/internal/testassets"
)

func TestAlpineWASIThreads(t *testing.T) {
	bundle := testassets.Bundle(t)
	fixture := testassets.Fixture(t, "threads.wasm")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	if e := os.WriteFile(filepath.Join(dir, "threads"), fixture, 0755); e != nil {
		t.Fatal(e)
	}
	vm, e := unkernel.Open(ctx, unkernel.Config{Assets: bundle, WASI: true, MemoryMiB: 128, Mounts: []unkernel.Mount{{HostPath: dir, GuestPath: "/mnt/test", ReadOnly: true}}})
	if e != nil {
		t.Fatal(e)
	}
	defer vm.Close()
	r, e := vm.Exec(ctx, unkernel.Command{Path: "/mnt/test/threads"}, nil)
	if e != nil || r.ExitCode != 42 {
		t.Fatalf("shared-memory atomic result: exit %d, stderr %s, error %v", r.ExitCode, r.Stderr, e)
	}
}
