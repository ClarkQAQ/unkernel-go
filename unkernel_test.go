package unkernel_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"unkernel"
	"unkernel/assets"
	"unkernel/guest/hostcmd"
	"unkernel/internal/testassets"
	"unkernel/storage/snapshot"
)

func open(t *testing.T, cfg unkernel.Config) *unkernel.VM {
	t.Helper()
	cfg.Assets = testassets.Bundle(t)
	v, e := unkernel.Open(t.Context(), cfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = v.Close() })
	return v
}
func shell(t *testing.T, v *unkernel.VM, script string) unkernel.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	r, e := v.Exec(ctx, unkernel.Command{Path: "/bin/sh", Args: []string{"-c", script}, User: "root"}, nil)
	if e != nil {
		t.Fatal(e)
	}
	return r
}
func TestAlpineExec(t *testing.T) {
	v := open(t, unkernel.Config{MemoryMiB: 128})
	r := shell(t, v, "cat /etc/alpine-release; uname -m; echo guest-error >&2; exit 7")
	if string(r.Stdout) != "3.24.4\naarch64\n" || string(r.Stderr) != "guest-error\n" || r.ExitCode != 7 {
		t.Fatalf("%+v", r)
	}
}

func TestAlpineMemoryAssets(t *testing.T) {
	bundle := testassets.Bundle(t)
	wasm, err := bundle.Kernel.Read()
	if err != nil {
		t.Fatal(err)
	}
	distro, err := bundle.Distro.Read()
	if err != nil {
		t.Fatal(err)
	}
	source, err := assets.FromReader(bytes.NewReader(wasm))
	if err != nil {
		t.Fatal(err)
	}
	vm, err := unkernel.Open(t.Context(), unkernel.Config{
		Assets:    assets.Bundle{Kernel: source, Distro: assets.Bytes(distro)},
		MemoryMiB: 128,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if result := shell(t, vm, "cat /etc/alpine-release"); result.ExitCode != 0 || string(result.Stdout) != "3.24.4\n" {
		t.Fatalf("%+v", result)
	}
}

func TestMissingAsset(t *testing.T) {
	cfg := unkernel.Config{Assets: assets.Directory(t.TempDir())}
	vm, err := unkernel.Open(t.Context(), cfg)
	if err == nil {
		vm.Close()
		t.Fatal("booted with a missing kernel")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing kernel: %v", err)
	}
}

func TestAlpineSMP(t *testing.T) {
	if testing.Short() {
		t.Skip("boots Alpine with multiple vCPUs")
	}
	vm := open(t, unkernel.Config{CPUs: 2, MemoryMiB: 256})
	result := shell(t, vm, "nproc")
	if result.ExitCode != 0 || string(result.Stdout) != "2\n" {
		t.Fatalf("%+v", result)
	}
}
func TestRootSurvivesReopen(t *testing.T) {
	for _, kind := range []string{"file", "directory"} {
		t.Run(kind, func(t *testing.T) {
			cfg := unkernel.Config{MemoryMiB: 128}
			path := filepath.Join(t.TempDir(), "data")
			if kind == "file" {
				cfg.DataFile = path
			} else {
				cfg.DataDir = path
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			v := open(t, cfg)
			r := shell(t, v, "echo persistent > /etc/marker")
			if r.ExitCode != 0 {
				t.Fatal(string(r.Stderr))
			}
			if err := v.Sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			r = shell(t, open(t, cfg), "cat /etc/marker")
			if string(r.Stdout) != "persistent\n" {
				t.Fatalf("%+v", r)
			}
		})
	}
}
func TestDirectoryMount(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "host"), []byte("from host"), 0600); err != nil {
		t.Fatal(err)
	}
	v := open(t, unkernel.Config{MemoryMiB: 128, Mounts: []unkernel.Mount{{HostPath: dir, GuestPath: "/work"}}})
	r := shell(t, v, "cat /work/host; printf guest >/work/result")
	if r.ExitCode != 0 || string(r.Stdout) != "from host" {
		t.Fatalf("%+v", r)
	}
	if b, e := os.ReadFile(filepath.Join(dir, "result")); e != nil || string(b) != "guest" {
		t.Fatalf("%s %v", b, e)
	}
}
func TestMachineSnapshot(t *testing.T) {
	cfg := unkernel.Config{MemoryMiB: 128}
	v := open(t, cfg)
	r := shell(t, v, "echo before >/tmp/state")
	if r.ExitCode != 0 {
		t.Fatal(string(r.Stderr))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	s, err := v.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err = s.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	cfg.Restore, err = snapshot.Decode(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if err = v.Close(); err != nil {
		t.Fatal(err)
	}
	r = shell(t, open(t, cfg), "cat /tmp/state")
	if r.ExitCode != 0 || string(r.Stdout) != "before\n" {
		t.Fatalf("%+v", r)
	}
}

func TestHostCommand(t *testing.T) {
	v := open(t, unkernel.Config{MemoryMiB: 128, Commands: map[string]hostcmd.Handler{
		"goupper": func(_ context.Context, c hostcmd.Invocation) (uint8, error) {
			b, err := io.ReadAll(c.Stdin)
			if err != nil {
				return 1, err
			}
			fmt.Fprintf(c.Stdout, "%s:%s", c.Args[0], bytes.ToUpper(b))
			return 12, nil
		},
	}})
	r := shell(t, v, "printf alpine | /run/kw/bin/goupper hello")
	if string(r.Stdout) != "hello:ALPINE" || r.ExitCode != 12 {
		t.Fatalf("%+v", r)
	}
}

func TestTypeScriptSnapshot(t *testing.T) {
	sdk := os.Getenv("UNKERNEL_TS_SDK")
	if sdk == "" {
		t.Skip("set UNKERNEL_TS_SDK to the pinned upstream dist/node.mjs")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "machine.snap")
	data := filepath.Join(dir, "data.raw")
	root := filepath.Join(testassets.Dir(t), "alpine.erofs")
	node := func(op string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "node", "tools/interop/interop.mjs", sdk, op, file, root, data)
		if b, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("%s: %s: %v", op, b, e)
		}
	}
	cfg := unkernel.Config{MemoryMiB: 128, DataFile: data}
	v := open(t, cfg)
	if shell(t, v, "echo go > /tmp/interop").ExitCode != 0 {
		t.Fatal("guest write failed")
	}
	s, err := v.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Encode(f); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	_ = v.Close()
	node("read")
	node("write")
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Restore, err = snapshot.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if r := shell(t, open(t, cfg), "cat /tmp/interop"); string(r.Stdout) != "ts\n" {
		t.Fatalf("%+v", r)
	}
}

func TestSharedMemory(t *testing.T) {
	v := open(t, unkernel.Config{MemoryMiB: 128, SharedMemory: true})
	if r := shell(t, v, "test -c /dev/kwshm"); r.ExitCode != 0 {
		t.Fatal("missing kwshm")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	f, err := v.SHM.Create(ctx, "go-shm", 6, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Release(ctx)
	if _, err = f.WriteAt([]byte("alpine"), 0); err != nil {
		t.Fatal(err)
	}
	if r := shell(t, v, "cat /dev/shm/go-shm; printf guest! >/dev/shm/go-shm"); string(r.Stdout) != "alpine" || r.ExitCode != 0 {
		t.Fatalf("%+v", r)
	}
	if err = f.Refresh(ctx, true); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	if _, err = f.ReadAt(b, 0); err != nil || string(b) != "guest!" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestSetCommands(t *testing.T) {
	vm := open(t, unkernel.Config{MemoryMiB: 128})
	handlers := map[string]hostcmd.Handler{"postboot": func(_ context.Context, c hostcmd.Invocation) (uint8, error) {
		_, e := io.WriteString(c.Stdout, "installed")
		return 0, e
	}}
	if e := vm.SetCommands(t.Context(), handlers); e != nil {
		t.Fatal(e)
	}
	if r := shell(t, vm, "/run/kw/bin/postboot"); string(r.Stdout) != "installed" || r.ExitCode != 0 {
		t.Fatalf("%+v", r)
	}
	if e := vm.SetCommands(t.Context(), nil); e != nil {
		t.Fatal(e)
	}
	if r := shell(t, vm, "test ! -e /run/kw/bin/postboot"); r.ExitCode != 0 {
		t.Fatal("command still linked in guest")
	}
}
func TestAttachRestoredTerminal(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	vm := open(t, unkernel.Config{MemoryMiB: 128})
	p, err := vm.Spawn(ctx, unkernel.Command{
		Path: "/bin/sh", Args: []string{"-c", "read line && echo received-$line && exit 6"},
		PTY: true, DetachID: "saved-shell", Cols: 91, Rows: 35,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	img, err := vm.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = vm.Close(); err != nil {
		t.Fatal(err)
	}
	restored := open(t, unkernel.Config{Restore: img})
	list := restored.Sessions()
	if len(list) != 1 || list[0].ID != p.SessionID || list[0].Cols != 91 || list[0].Rows != 35 {
		t.Fatalf("saved terminal metadata %+v", list)
	}
	resumed, err := restored.Attach(ctx, p.SessionID, 0, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if _, err = io.WriteString(resumed.Stdin, "continued\n"); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(resumed.Stdout)
	exit, waitErr := resumed.Wait()
	if err != nil || waitErr != nil || exit.ExitCode != 6 || !bytes.Contains(out, []byte("received-continued")) {
		t.Fatalf("resumed terminal: %q exit=%+v read=%v wait=%v", out, exit, err, waitErr)
	}
}

func TestRejectStaleRootDisk(t *testing.T) {
	cfg := unkernel.Config{Assets: testassets.Bundle(t), DataFile: filepath.Join(t.TempDir(), "data.raw"), MemoryMiB: 128}
	vm := open(t, cfg)
	if r := shell(t, vm, "echo one >/etc/marker; sync"); r.ExitCode != 0 {
		t.Fatal(r)
	}
	image, e := vm.Snapshot(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	if r := shell(t, vm, "echo two >/etc/marker; sync"); r.ExitCode != 0 {
		t.Fatal(r)
	}
	if e = vm.Close(); e != nil {
		t.Fatal(e)
	}
	cfg.Restore = image
	bad, e := unkernel.Open(t.Context(), cfg)
	if e == nil {
		bad.Close()
		t.Fatal("restored stale disk generation")
	}
}
