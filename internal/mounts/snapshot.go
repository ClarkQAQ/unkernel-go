package mounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	"unkernel/internal/vsock"
)

type Binding struct {
	HostPath string
	ReadOnly bool
}
type dirEntry struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Ino  string `json:"ino,omitempty"`
	Dev  string `json:"dev,omitempty"`
}
type openState struct {
	Read   bool   `json:"read"`
	Write  bool   `json:"write"`
	Append bool   `json:"append"`
	Ino    string `json:"ino"`
}
type fidState struct {
	FID    uint32     `json:"fid"`
	Path   string     `json:"path"`
	Type   string     `json:"type"`
	Open   *openState `json:"open,omitempty"`
	Orphan bool       `json:"orphan,omitempty"`
	Gone   bool       `json:"gone,omitempty"`
	Dir    []dirEntry `json:"dir,omitempty"`
}
type exportState struct {
	Name  string            `json:"name"`
	Conn  vsock.StreamState `json:"conn"`
	Msize uint32            `json:"msize"`
	Fids  []fidState        `json:"fids"`
}
type mountState struct {
	Path     string      `json:"path"`
	ReadOnly bool        `json:"readOnly"`
	Export   exportState `json:"export"`
}
type tableState struct {
	Next   uint64       `json:"next"`
	Mounts []mountState `json:"mounts"`
}

func (s *Server) Mounted(p string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.guests[path.Clean(p)] != nil
}
func (s *Server) Save() (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.exports) == 0 {
		return nil, nil
	}
	state := tableState{Next: s.next + 1}
	for c, ss := range s.sessions {
		if !ss.mu.TryLock() {
			return nil, errors.New("9P request in flight")
		}
		m, err := ss.save(c)
		ss.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if m != nil {
			state.Mounts = append(state.Mounts, *m)
		}
	}
	if len(state.Mounts) != len(s.exports) {
		return nil, errors.New("9P export is not attached")
	}
	sort.Slice(state.Mounts, func(i, j int) bool { return state.Mounts[i].Path < state.Mounts[j].Path })
	return json.Marshal(state)
}
func (s *session) save(c *vsock.Conn) (*mountState, error) {
	e := s.export
	if e == nil {
		return nil, nil
	}
	cs, err := c.State()
	if err != nil {
		return nil, err
	}
	m := &mountState{e.guestPath, e.readOnly, exportState{Name: e.name, Conn: cs, Msize: s.msize}}
	for id, f := range s.fids {
		x := fidState{FID: id, Path: path.Join("/", f.name), Type: f.kind, Gone: f.gone, Dir: f.dir}
		if f.file != nil && f.kind == "file" {
			if f.gone {
				x.Orphan = true
			} else {
				st, err := f.file.Stat()
				if err != nil {
					return nil, err
				}
				id, err := openFileID(f.file, f.name, st)
				if err != nil {
					return nil, err
				}
				x.Open = &openState{f.flags&3 != 1, f.flags&3 != 0, f.append, strconv.FormatUint(id, 10)}
			}
		}
		m.Export.Fids = append(m.Export.Fids, x)
	}
	sort.Slice(m.Export.Fids, func(i, j int) bool { return m.Export.Fids[i].FID < m.Export.Fids[j].FID })
	return m, nil
}

func (s *Server) Restore(raw json.RawMessage, bind map[string]Binding) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var state tableState
	if e := json.Unmarshal(raw, &state); e != nil {
		return e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return os.ErrClosed
	}
	if len(s.exports) > 0 {
		return errors.New("9P server already has exports")
	}
	if state.Next > 0 {
		s.next = state.Next - 1
	}
	for _, m := range state.Mounts {
		b, ok := bind[m.Path]
		if !ok || b.ReadOnly != m.ReadOnly {
			return fmt.Errorf("9P restore: missing matching mount at %s", m.Path)
		}
		if s.guests[m.Path] != nil || s.exports[m.Export.Name] != nil || m.Export.Conn.LocalPort != 564 || m.Export.Msize < 256 || m.Export.Msize > maxSize {
			return errors.New("invalid 9P export snapshot")
		}
		root, err := os.OpenRoot(b.HostPath)
		if err != nil {
			return err
		}
		e := &export{root: root, name: m.Export.Name, guestPath: m.Path, readOnly: b.ReadOnly}
		s.exports[e.name] = e
		s.guests[e.guestPath] = e
		ss := &session{findExport: s.lookup, export: e, fids: make(map[uint32]*fid), msize: m.Export.Msize}
		for _, x := range m.Export.Fids {
			if !path.IsAbs(x.Path) || path.Clean(x.Path) != x.Path || ss.fids[x.FID] != nil {
				ss.clear()
				return errors.New("invalid 9P fid snapshot")
			}
			name := strings.TrimPrefix(x.Path, "/")
			if name == "" {
				name = "."
			}
			f := &fid{name: name, kind: x.Type, gone: x.Gone || x.Orphan, dir: x.Dir}
			ss.fids[x.FID] = f
			st, err := root.Lstat(name)
			if err != nil || kind(st) != x.Type {
				f.gone = true
			}
			if f.gone || x.Open == nil {
				continue
			}
			o := x.Open
			mode := os.O_RDONLY
			if o.Write {
				if b.ReadOnly {
					ss.clear()
					return errors.New("writable fid on read-only export")
				}
				mode = os.O_WRONLY
				if o.Read {
					mode = os.O_RDWR
				}
			}
			f.flags = uint32(mode)
			if o.Append {
				mode |= os.O_APPEND
				f.append = true
			}
			f.file, err = root.OpenFile(name, mode, 0)
			if err != nil {
				f.gone = true
				continue
			}
			st, err = f.file.Stat()
			if err == nil && kind(st) == "file" {
				id, idErr := openFileID(f.file, name, st)
				// Hosts without file IDs can save a path-based identity.
				if idErr == nil && (strconv.FormatUint(id, 10) == o.Ino || strconv.FormatUint(inode(name, st), 10) == o.Ino) {
					continue
				}
			}
			f.file.Close()
			f.file = nil
			f.gone = true
		}
		c, err := s.h.Adopt(m.Export.Conn)
		if err != nil {
			ss.clear()
			return err
		}
		s.startSession(c, ss)
	}
	return nil
}
