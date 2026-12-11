package mounts

import (
	"os"
	"testing"

	"unkernel/internal/vsock"
)

func TestRestoreOpenFidAndReplacedInode(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/open", []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, err := root.Open("open")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := vsock.New(nil)
	defer h.Close()
	h.Init(3, 8192)
	c, err := h.Adopt(vsock.StreamState{LocalPort: 564, RemotePort: 88, PeerBufAlloc: 65536})
	if err != nil {
		t.Fatal(err)
	}
	e := &export{root: root, name: "fs1", guestPath: "/mnt/work"}
	sess := &session{msize: maxSize, export: e, fids: map[uint32]*fid{4: {name: "open", kind: "file", file: f}, 3: {name: ".", kind: "dir"}}}
	source := &Server{sessions: map[*vsock.Conn]*session{c: sess}, next: 1, exports: map[string]*export{e.name: e}}
	raw, err := source.Save()
	if err != nil {
		t.Fatal(err)
	}
	check := func(stale bool) {
		t.Helper()
		target := vsock.New(nil)
		defer target.Close()
		s, err := New(target)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Restore(raw, map[string]Binding{"/mnt/work": {HostPath: dir}}); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, ss := range s.sessions {
			ff := ss.fids[4]
			if ff == nil || ff.gone != stale || (!stale && ff.file == nil) {
				t.Fatalf("wrong restored fid %#v", ff)
			}
		}
	}
	check(false)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(dir+"/open", dir+"/moved"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(dir+"/open", []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	check(true)
}
