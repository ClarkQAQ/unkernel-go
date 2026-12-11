package disk

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unkernel/storage/snapshot"
)

type State = snapshot.Disk
type SnapshotDevice interface {
	SnapshotState() (State, error)
	SnapshotSeal() (State, error)
}
type generation struct {
	UID   string `json:"uid"`
	Gen   uint64 `json:"gen"`
	dirty bool
	path  string
}

func openGeneration(path string) (generation, error) {
	g := generation{path: path}
	b, e := os.ReadFile(path)
	if errors.Is(e, fs.ErrNotExist) {
		return g, nil
	}
	if e != nil {
		return g, e
	}
	if e = json.Unmarshal(b, &g); e != nil {
		return g, e
	}
	if g.UID == "" {
		return g, errors.New("missing disk snapshot identity")
	}
	return g, nil
}
func (g *generation) save() error {
	b, e := json.Marshal(g)
	if e != nil {
		return e
	}
	parent := filepath.Dir(g.path)
	f, e := os.CreateTemp(parent, ".kwsnap-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(append(b, '\n'))
	if e == nil {
		e = f.Sync()
	}
	e = errors.Join(e, f.Close())
	if e != nil {
		return e
	}
	if e = os.Rename(f.Name(), g.path); e != nil {
		return e
	}
	return syncDir(parent)
}
func (g *generation) write() error {
	if g.dirty {
		return nil
	}
	g.Gen++
	if g.UID != "" {
		if e := g.save(); e != nil {
			g.Gen--
			return e
		}
	}
	g.dirty = true
	return nil
}
func (g *generation) seal() error {
	if g.UID == "" {
		var b [16]byte
		if _, e := rand.Read(b[:]); e != nil {
			return e
		}
		g.UID = hex.EncodeToString(b[:])
		if e := g.save(); e != nil {
			g.UID = ""
			return e
		}
	}
	g.dirty = false
	return nil
}
func (g *generation) identity(kind string, size int64) string {
	uid := g.UID
	if uid == "" {
		uid = "-"
	}
	return fmt.Sprintf("%s uid=%s size=%d", kind, uid, size)
}
func (d *fileDisk) SnapshotState() (State, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.snapshotState()
}
func (d *fileDisk) snapshotState() (State, error) {
	st, e := d.f.Stat()
	if e != nil {
		return State{}, e
	}
	s := State{Name: d.f.Name(), Identity: d.gen.identity("file", d.size), Gen: d.gen.Gen, Stamp: fmt.Sprintf("size=%d mtime=%d", st.Size(), st.ModTime().UnixNano())}
	if d.ro {
		s.Identity = fmt.Sprintf("file-ro size=%d", d.size)
		s.Gen = 0
	}
	return s, nil
}
func (d *fileDisk) SnapshotSeal() (State, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.ro {
		if e := d.f.Sync(); e != nil {
			return State{}, e
		}
		if e := d.gen.seal(); e != nil {
			return State{}, e
		}
	}
	return d.snapshotState()
}
func (d *directory) SnapshotState() (State, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.snapshotState()
}
func (d *directory) snapshotState() (State, error) {
	if d.closed {
		return State{}, fs.ErrClosed
	}
	if d.header != nil {
		return d.opfsState(), nil
	}
	items, e := os.ReadDir(d.path)
	if e != nil {
		return State{}, e
	}
	h := sha256.New()
	for _, item := range items {
		name := item.Name()
		if name != "geometry" {
			if !strings.HasPrefix(name, "e") {
				continue
			}
			if _, e := strconv.ParseUint(name[1:], 10, 63); e != nil {
				continue
			}
		}
		info, e := item.Info()
		if e != nil {
			return State{}, e
		}
		fmt.Fprintf(h, "%s %d %d\n", name, info.Size(), info.ModTime().UnixNano())
	}
	return State{Name: d.path, Identity: d.gen.identity("dir", d.size), Gen: d.gen.Gen, Stamp: hex.EncodeToString(h.Sum(nil))}, nil
}
func (d *directory) SnapshotSeal() (State, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e := d.syncLocked(); e != nil {
		return State{}, e
	}
	if d.header != nil {
		d.gen.dirty = false
		return d.opfsState(), nil
	}
	if e := d.gen.seal(); e != nil {
		return State{}, e
	}
	return d.snapshotState()
}
