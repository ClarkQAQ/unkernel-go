package mounts

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

type fid struct {
	name   string
	file   *os.File
	append bool
	dir    []dirEntry
	flags  uint32
	gone   bool
	kind   string
}
type session struct {
	mu         sync.Mutex
	findExport func(string) *export
	export     *export
	msize      uint32
	fids       map[uint32]*fid
}

func (s *session) drop(n uint32) {
	if f := s.fids[n]; f != nil {
		if f.file != nil {
			f.file.Close()
		}
		delete(s.fids, n)
	}
}
func (s *session) clear() {
	for n := range s.fids {
		s.drop(n)
	}
}
func (s *session) fid(n uint32) *fid {
	f := s.fids[n]
	if f == nil {
		fail(wireError(9))
	}
	return f
}
func (r *reader) name() string {
	n := r.str()
	if n == "" || n == "." || n == ".." || strings.ContainsAny(n, "/\x00") || !filepath.IsLocal(n) || filepath.Base(n) != n {
		fail(wireError(22))
	}
	return n
}
func (s *session) stat(f *fid) os.FileInfo {
	var st os.FileInfo
	var err error
	if f.file != nil {
		st, err = f.file.Stat()
	} else {
		st, err = s.export.root.Lstat(f.name)
	}
	fail(err)
	return st
}

func entType(m fs.FileMode) (qid, dt byte, mode uint32) {
	switch {
	case m.IsDir():
		return 0x80, 4, 0040000
	case m&os.ModeSymlink != 0:
		return 2, 10, 0120000
	default:
		return 0, 8, 0100000
	}
}

func inode(name string, st fs.FileInfo) uint64 {
	if id, ok := fileID(st); ok && name != "." {
		return id
	}
	name = path.Join("/", name)
	a, b := uint32(0x811c9dc5), uint32(0x050c5d1f)
	for _, v := range utf16.Encode([]rune(name)) {
		a = (a ^ uint32(v)) * 0x01000193
		b = (b^uint32(v))*0x01000193 ^ (b >> 15)
	}
	return 1<<63 | uint64((a>>1)|0x40000000)<<32 | uint64(b)
}

func (w *writer) qid(name string, st fs.FileInfo) {
	qt, _, _ := entType(st.Mode())
	w.u8(qt)
	v := uint32(st.ModTime().UnixMicro()) ^ uint32(st.Size())*0x9e3779b1
	if v == 0 {
		v = 1
	}
	w.u32(v)
	w.u64(inode(name, st))
}
func kind(st fs.FileInfo) string {
	if st.IsDir() {
		return "dir"
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return "symlink"
	}
	return "file"
}
func (s *session) writable() {
	if s.export.readOnly {
		fail(wireError(30))
	}
}
func (s *session) handle(op byte, r *reader, w *writer) {
	switch op {
	case 100:
		n := r.u32()
		v := r.str()
		if n < 256 {
			fail(wireError(22))
		}
		s.msize = min(n, maxSize)
		s.clear()
		s.export = nil
		w.u32(s.msize)
		if strings.HasPrefix(v, "9P2000.L") {
			w.str("9P2000.L")
		} else {
			w.str("unknown")
		}
		return
	case 104:
		n := r.u32()
		r.u32()
		r.str()
		e := s.findExport(r.str())
		if e == nil || (s.export != nil && s.export != e) {
			fail(wireError(2))
		}
		s.export = e
		f := &fid{name: ".", kind: "dir"}
		st := s.stat(f)
		s.drop(n)
		s.fids[n] = f
		w.qid(f.name, st)
		return
	case 108:
		return
	}
	if s.export == nil {
		fail(wireError(95))
	}
	root := s.export.root
	n := r.u32()
	f := s.fid(n)
	if f.gone && op != 120 && !(f.file != nil && (op == 24 || op == 50 || op == 116 || op == 118 || op == 26)) {
		fail(wireError(116))
	}
	switch op {
	case 8:
		w.u32(0x01021997)
		w.u32(4096)
		for range 6 {
			w.u64(0)
		}
		w.u32(255)
	case 110:
		to := r.u32()
		count := int(r.u16())
		name := f.name
		q := writer(nil)
		walked := 0
		for range count {
			part := r.str()
			if part == ".." {
				name = path.Dir(name)
			} else {
				if !filepath.IsLocal(part) || filepath.Base(part) != part || part == "" || part == "." || strings.ContainsRune(part, 0) {
					fail(wireError(22))
				}
				name = path.Join(name, part)
			}
			st, err := root.Lstat(name)
			if err != nil {
				if walked == 0 {
					fail(err)
				}
				break
			}
			q.qid(name, st)
			walked++
		}
		if walked == count {
			s.drop(to)
			st, err := root.Lstat(name)
			fail(err)
			s.fids[to] = &fid{name: name, kind: kind(st)}
		}
		w.u16(uint16(walked))
		*w = append(*w, q...)
	case 120, 122:
		s.drop(n)
		if op == 122 {
			s.writable()
			if f.name == "." {
				fail(wireError(16))
			}
			fail(root.Remove(f.name))
			s.invalidate(f.name)
		}
	case 12, 14:
		name := f.name
		if op == 14 {
			s.writable()
			name = path.Join(name, r.name())
		}
		flags := r.u32()
		perm := fs.FileMode(0)
		if op == 14 {
			perm = fs.FileMode(r.u32() & 0777)
		}
		if flags&3 != 0 || flags&0x200 != 0 {
			s.writable()
		}
		mode := int(flags & 3)
		if mode == 3 {
			fail(wireError(22))
		}
		if op == 14 {
			mode |= os.O_CREATE
		}
		if flags&0x80 != 0 {
			mode |= os.O_EXCL
		}
		if flags&0x200 != 0 {
			mode |= os.O_TRUNC
		}
		if flags&0x400 != 0 {
			mode |= os.O_APPEND
		}
		file, e := root.OpenFile(name, mode, perm)
		fail(e)
		if f.file != nil {
			f.file.Close()
		}
		f.name = name
		f.file = file
		f.flags = flags
		f.kind = kind(s.stat(f))
		f.append = flags&0x400 != 0
		f.dir = nil
		w.qid(name, s.stat(f))
		w.u32(0)
	case 24:
		st := s.stat(f)
		_, _, typ := entType(st.Mode())
		w.u64(0x7ff)
		w.qid(f.name, st)
		perm := uint32(st.Mode().Perm())
		if runtime.GOOS == "windows" {
			perm |= (perm & 0444) >> 2
		}
		w.u32(typ | perm)
		w.u32(1000)
		w.u32(1000)
		w.u64(1)
		w.u64(0)
		w.u64(uint64(st.Size()))
		w.u64(4096)
		w.u64(uint64((st.Size() + 511) / 512))
		for range 3 {
			w.u64(uint64(st.ModTime().Unix()))
			w.u64(uint64(st.ModTime().Nanosecond()))
		}
		for range 4 {
			w.u64(0)
		}
	case 26:
		s.writable()
		valid, mode := r.u32(), r.u32()
		r.u32()
		r.u32()
		size := r.u64()
		at := time.Unix(int64(r.u64()), int64(r.u64()))
		mt := time.Unix(int64(r.u64()), int64(r.u64()))
		if valid&1 != 0 {
			if f.file != nil {
				fail(f.file.Chmod(fs.FileMode(mode & 0777)))
			} else {
				fail(root.Chmod(f.name, fs.FileMode(mode&0777)))
			}
		}
		if valid&8 != 0 {
			if f.file != nil {
				fail(f.file.Truncate(int64(size)))
			} else {
				fp, e := root.OpenFile(f.name, os.O_WRONLY, 0)
				fail(e)
				defer fp.Close()
				fail(fp.Truncate(int64(size)))
			}
		}
		if valid&48 != 0 {
			old := s.stat(f).ModTime()
			if valid&16 == 0 {
				at = old
			} else if valid&128 == 0 {
				at = time.Now()
			}
			if valid&32 == 0 {
				mt = old
			} else if valid&256 == 0 {
				mt = time.Now()
			}
			fail(root.Chtimes(f.name, at, mt))
		}
	case 40:
		off := r.u64()
		count := min(r.u32(), s.msize-11)
		if off == 0 || f.dir == nil {
			fp, e := root.Open(f.name)
			fail(e)
			defer fp.Close()
			entries, e := fp.ReadDir(-1)
			fail(e)
			f.dir = []dirEntry{{Name: ".", Type: "dir"}, {Name: "..", Type: "dir"}}
			for _, v := range entries {
				k := "file"
				if v.IsDir() {
					k = "dir"
				} else if v.Type()&os.ModeSymlink != 0 {
					k = "symlink"
				}
				f.dir = append(f.dir, dirEntry{Name: v.Name(), Type: k})
			}
		}
		result := writer(nil)
		for i := off; i < uint64(len(f.dir)); i++ {
			ent := f.dir[i]
			name := ent.Name
			full := path.Join(f.name, name)
			if name == ".." && f.name == "." {
				full = "."
			}
			if len(result)+24+len(name) > int(count) {
				break
			}
			st, e := root.Lstat(full)
			if errors.Is(e, fs.ErrNotExist) {
				continue
			}
			fail(e)
			result.qid(full, st)
			_, dt, _ := entType(st.Mode())
			result.u64(i + 1)
			result.u8(dt)
			result.str(name)
		}
		w.u32(uint32(len(result)))
		*w = append(*w, result...)
	case 116:
		if f.file == nil {
			fail(wireError(9))
		}
		off := int64(r.u64())
		count := min(r.u32(), s.msize-11)
		buf := make([]byte, count)
		m, e := f.file.ReadAt(buf, off)
		if !errors.Is(e, io.EOF) {
			fail(e)
		}
		w.u32(uint32(m))
		*w = append(*w, buf[:m]...)
	case 118:
		s.writable()
		if f.file == nil {
			fail(wireError(9))
		}
		off := int64(r.u64())
		b := r.take(int(r.u32()))
		var m int
		var e error
		if f.append {
			m, e = f.file.Write(b)
		} else {
			m, e = f.file.WriteAt(b, off)
		}
		fail(e)
		w.u32(uint32(m))
	case 16, 72:
		s.writable()
		name := path.Join(f.name, r.name())
		if op == 16 {
			target := r.str()
			fail(root.Symlink(target, name))
		} else {
			fail(root.Mkdir(name, fs.FileMode(r.u32()&0777)))
		}
		st, e := root.Lstat(name)
		fail(e)
		w.qid(name, st)
	case 22:
		target, e := root.Readlink(f.name)
		fail(e)
		w.str(filepath.ToSlash(target))
	case 50:
		if f.file != nil {
			fail(f.file.Sync())
		}
	case 70:
		s.writable()
		source := s.fid(r.u32())
		dst := path.Join(f.name, r.name())
		fail(root.Link(source.name, dst))
	case 76:
		s.writable()
		name := path.Join(f.name, r.name())
		flags := r.u32()
		st, e := root.Lstat(name)
		fail(e)
		if st.IsDir() && flags&0x200 == 0 {
			fail(wireError(21))
		}
		if !st.IsDir() && flags&0x200 != 0 {
			fail(wireError(20))
		}
		fail(root.Remove(name))
		s.invalidate(name)
	case 20, 74:
		s.writable()
		from := f.name
		if op == 74 {
			from = path.Join(f.name, r.name())
		}
		to := path.Join(s.fid(r.u32()).name, r.name())
		if from == "." {
			fail(wireError(16))
		}
		if from == to {
			return
		}
		fail(root.Rename(from, to))
		s.invalidate(to)
		for _, other := range s.fids {
			if other.name == from || strings.HasPrefix(other.name, from+"/") {
				other.name = to + strings.TrimPrefix(other.name, from)
			}
		}
	case 52:
		w.u8(0)
	case 54:
		r.u8()
		w.u8(2)
		w.u64(r.u64())
		w.u64(r.u64())
		w.u32(r.u32())
		w.str(r.str())
	default:
		fail(wireError(95))
	}
}
func (s *session) invalidate(name string) {
	for _, f := range s.fids {
		if f.name == name || strings.HasPrefix(f.name, name+"/") {
			f.gone = true
		}
	}
}
