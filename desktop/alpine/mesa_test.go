package alpine_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"testing"
	"time"

	"unkernel"
	"unkernel/desktop/alpine"
	"unkernel/internal/testassets"
)

func TestAlpineMesa(t *testing.T) {
	if os.Getenv("UNKERNEL_GPU_HARDWARE") != "1" {
		t.Skip("set UNKERNEL_GPU_HARDWARE=1 for a native GPU")
	}
	bundle := testassets.Bundle(t)
	glesFixture := testassets.Fixture(t, "gles-check.gz")
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	vm, e := unkernel.Open(ctx, unkernel.Config{Assets: bundle, GL: true, MemoryMiB: 256})
	if e != nil {
		t.Fatal(e)
	}
	defer vm.Close()
	if e = alpine.Install(ctx, vm); e != nil {
		t.Fatal(e)
	}
	z, e := gzip.NewReader(bytes.NewReader(glesFixture))
	if e != nil {
		t.Fatal(e)
	}
	defer z.Close()
	executable, e := io.ReadAll(z)
	if e != nil {
		t.Fatal(e)
	}
	r, e := vm.Exec(ctx, unkernel.Command{Path: "/bin/sh", Args: []string{"-ec", "cat > /tmp/gles-check; chmod +x /tmp/gles-check; exec /usr/bin/kw-gl /tmp/gles-check"}, User: "root"}, executable)
	if e != nil || r.ExitCode != 0 || !bytes.Contains(r.Stdout, []byte("16 GLES pixels verified")) {
		t.Fatalf("Alpine Mesa exit %d: %v %s %s", r.ExitCode, e, r.Stdout, r.Stderr)
	}
	t.Logf("%s", r.Stdout)
}
