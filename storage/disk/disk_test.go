package disk

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

func testTemplate(size int64) []byte {
	header := make([]byte, 32)
	copy(header, "KWSPARS1")
	binary.LittleEndian.PutUint64(header[8:], uint64(size))
	binary.LittleEndian.PutUint32(header[16:], 4096)
	binary.LittleEndian.PutUint32(header[20:], 1)
	binary.LittleEndian.PutUint64(header[24:], 3)
	return append(header, bytes.Repeat([]byte{0x35}, 4096)...)
}
func TestPersistence(t *testing.T) {
	for _, kind := range []string{"raw", "directory"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "disk")
			var compressed bytes.Buffer
			gz := gzip.NewWriter(&compressed)
			gz.Write(testTemplate(3 * extentSize))
			gz.Close()
			create := CreateFile
			open := func(s string) (Device, error) { return OpenFile(s, false) }
			if kind == "directory" {
				create = CreateDirectory
				open = OpenDirectory
			}
			d, e := create(path, &compressed)
			if e != nil {
				t.Fatal(e)
			}
			block := make([]byte, 4096)
			if _, e = d.ReadAt(block, 3*4096); e != nil || !bytes.Equal(block, bytes.Repeat([]byte{0x35}, 4096)) {
				t.Fatalf("template block %x: %v", block[:8], e)
			}
			if _, e = d.ReadAt(block, extentSize); e != nil || !bytes.Equal(block, make([]byte, 4096)) {
				t.Fatal("hole did not read zero", e)
			}
			marker := []byte("crossing extents")
			if _, e = d.WriteAt(marker, extentSize-4); e != nil {
				t.Fatal(e)
			}
			before, e := d.(SnapshotDevice).SnapshotSeal()
			if e != nil {
				t.Fatal(e)
			}
			if e = d.Close(); e != nil {
				t.Fatal(e)
			}
			d, e = open(path)
			if e != nil {
				t.Fatal(e)
			}
			defer d.Close()
			now, e := d.(SnapshotDevice).SnapshotState()
			if e != nil || now != before {
				t.Fatalf("reopen changed snapshot %v %v: %v", before, now, e)
			}
			got := make([]byte, len(marker))
			if _, e = d.ReadAt(got, extentSize-4); e != nil || !bytes.Equal(got, marker) {
				t.Fatalf("marker %q: %v", got, e)
			}
			if e = d.WriteZeroes(extentSize-2, 6); e != nil {
				t.Fatal(e)
			}
			if _, e = d.ReadAt(got, extentSize-4); e != nil {
				t.Fatal(e)
			}
			clear(marker[2:8])
			if !bytes.Equal(got, marker) {
				t.Fatalf("zeroed %q", got)
			}
			now, e = d.(SnapshotDevice).SnapshotState()
			if e != nil || now.Gen != before.Gen+1 || now.Identity != before.Identity {
				t.Fatalf("generation: %v %v %v", now, before, e)
			}
			if e = d.Discard(extentSize, extentSize); e != nil {
				t.Fatal(e)
			}
			if e = d.Sync(); e != nil {
				t.Fatal(e)
			}
			if _, e = d.ReadAt(block, extentSize); e != nil || !bytes.Equal(block, make([]byte, 4096)) {
				t.Fatal("discard did not clear data")
			}
			if _, e = d.WriteAt(marker, d.Size()-2); !errors.Is(e, fs.ErrInvalid) {
				t.Fatal("out-of-range write", e)
			}
			if n, e := d.ReadAt(block, d.Size()-2); n != 2 || e != io.EOF {
				t.Fatal("short final read", n, e)
			}
			if _, e = create(path, bytes.NewReader(testTemplate(extentSize))); !errors.Is(e, fs.ErrExist) {
				t.Fatal("create replaced existing disk", e)
			}
		})
	}
}
func TestRejectTruncatedTemplate(t *testing.T) {
	for _, create := range []func(string, io.Reader) (Device, error){CreateFile, CreateDirectory} {
		path := filepath.Join(t.TempDir(), "disk")
		b := testTemplate(extentSize)
		if _, e := create(path, bytes.NewReader(b[:len(b)-1])); e == nil {
			t.Fatal("accepted truncated template")
		}
		if _, e := os.Stat(path); !errors.Is(e, fs.ErrNotExist) {
			t.Fatal("published partial disk", e)
		}
	}
}
func TestReadOnly(t *testing.T) {
	d := ReadOnlyBytes([]byte("Alpine"))
	if _, e := d.WriteAt(nil, 0); !errors.Is(e, fs.ErrPermission) {
		t.Fatal(e)
	}
	b := make([]byte, 8)
	if n, e := d.ReadAt(b, 0); n != 6 || e != io.EOF {
		t.Fatal(n, e)
	}
}

func TestDirectoryPreservesExistingFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "e0")
	if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if d, err := CreateDirectory(dir, bytes.NewReader(testTemplate(extentSize))); !errors.Is(err, fs.ErrExist) {
		if d != nil {
			d.Close()
		}
		t.Fatalf("initialize nonempty directory: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "existing" {
		t.Fatalf("existing extent %q: %v", b, err)
	}
}

func TestExclusiveWriter(t *testing.T) {
	for _, kind := range []string{"raw", "directory"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "disk")
			create := CreateFile
			open := func(p string) (Device, error) { return OpenFile(p, false) }
			if kind == "directory" {
				create = CreateDirectory
				open = OpenDirectory
			}
			first, e := create(path, bytes.NewReader(testTemplate(extentSize)))
			if e != nil {
				t.Fatal(e)
			}
			if other, e := open(path); !errors.Is(e, ErrInUse) {
				if other != nil {
					other.Close()
				}
				t.Fatalf("second writer: %v", e)
			}
			first.Close()
			d, e := open(path)
			if e != nil {
				t.Fatal(e)
			}
			d.Close()
		})
	}
}

func TestDirectoryTypeScript(t *testing.T) {
	checkout := os.Getenv("UNKERNEL_TS_SOURCE")
	if checkout == "" {
		t.Skip("set UNKERNEL_TS_SOURCE to upstream checkout")
	}
	dir := filepath.Join(t.TempDir(), "data")
	d, e := CreateDirectory(dir, bytes.NewReader(testTemplate(2*extentSize)))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = d.WriteAt([]byte("hello"), extentSize-2); e != nil {
		t.Fatal(e)
	}
	before, e := d.(SnapshotDevice).SnapshotSeal()
	if e != nil {
		t.Fatal(e)
	}
	if e = d.Close(); e != nil {
		t.Fatal(e)
	}
	b, e := exec.CommandContext(t.Context(), "node", "../../tools/interop/opfs.mjs", checkout, dir, strconv.FormatInt(extentSize-2, 10)).CombinedOutput()
	if e != nil {
		t.Fatalf("%s: %v", b, e)
	}
	var ts State
	if e = json.Unmarshal(b, &ts); e != nil {
		t.Fatal(e)
	}
	d, e = OpenDirectory(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	now, e := d.(SnapshotDevice).SnapshotState()
	if e != nil || now != ts || now.Gen != before.Gen+1 {
		t.Fatalf("state %+v %+v, %v", now, ts, e)
	}
	out := make([]byte, 5)
	if _, e = d.ReadAt(out, extentSize-2); e != nil || string(out) != "world" {
		t.Fatalf("%q %v", out, e)
	}
}

func TestRawExclusiveAcrossHardlinks(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "disk")
	d, e := CreateFile(original, bytes.NewReader(testTemplate(32768)))
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	alias := filepath.Join(dir, "alias")
	if e = os.Link(original, alias); e != nil {
		t.Skipf("hard links unavailable: %v", e)
	}
	if x, e := OpenFile(alias, false); !errors.Is(e, ErrInUse) {
		if x != nil {
			x.Close()
		}
		t.Fatalf("second writer via alias: %v", e)
	}
	ro, e := OpenFile(alias, true)
	if e != nil {
		t.Fatal(e)
	}
	defer ro.Close()
	if _, e = ro.ReadAt(make([]byte, 512), 0); e != nil {
		t.Fatal(e)
	}
}
func TestDirectoryExclusiveAcrossSymlink(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "device")
	d, e := CreateDirectory(original, bytes.NewReader(testTemplate(32768)))
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	alias := filepath.Join(dir, "link")
	if e = os.Symlink(original, alias); e != nil {
		t.Skipf("symlink unavailable: %v", e)
	}
	if x, e := OpenDirectory(alias); !errors.Is(e, ErrInUse) {
		if x != nil {
			x.Close()
		}
		t.Fatalf("second writer via symlink: %v", e)
	}
}
