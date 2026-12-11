package disk

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

const extentSize int64 = 8 << 20

type directory struct {
	header  *directoryHeader
	extent  int64
	lock    *os.File
	gen     generation
	mu      sync.Mutex
	path    string
	size    int64
	closed  bool
	handles map[int64]*os.File
}

func (d *directory) extentPath(i int64) string {
	return filepath.Join(d.path, "e"+strconv.FormatInt(i, 10))
}
func OpenDirectory(path string) (Device, error) {
	var e error
	if path, e = diskPath(path); e != nil {
		return nil, e
	}
	lock, e := lockWriter(path, false)
	if e != nil {
		return nil, e
	}
	d := &directory{path: path, lock: lock, extent: extentSize, handles: map[int64]*os.File{}}
	b, e := os.ReadFile(filepath.Join(path, "meta"))
	if e == nil {
		h, e := readDirectoryHeader(b)
		if e != nil {
			lock.Close()
			return nil, e
		}
		d.header, d.extent, d.size = &h, h.Extent, h.Size
		return d, nil
	}
	if !errors.Is(e, fs.ErrNotExist) {
		lock.Close()
		return nil, e
	}
	b, e = os.ReadFile(filepath.Join(path, "geometry"))
	if e != nil {
		lock.Close()
		return nil, e
	}
	if len(b) != 16 || string(b[:8]) != "KWGODIR1" {
		lock.Close()
		return nil, errors.New("invalid directory disk geometry")
	}
	d.size = int64(binary.LittleEndian.Uint64(b[8:]))
	if d.size < 0 || d.size%512 != 0 {
		lock.Close()
		return nil, errors.New("invalid directory disk size")
	}
	d.gen, e = openGeneration(filepath.Join(path, ".kwsnap"))
	if e != nil {
		lock.Close()
		return nil, e
	}
	return d, nil
}

// CreateDirectory initializes a new or empty directory with independently allocated 8 MiB extents.
func CreateDirectory(path string, src io.Reader) (Device, error) {
	if path == "" {
		return nil, fs.ErrInvalid
	}
	t, e := parseTemplate(src)
	if e != nil {
		return nil, e
	}
	path = filepath.Clean(path)
	resolved, statErr := diskPath(path)
	if statErr == nil {
		path = resolved
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return nil, statErr
	}
	lock, e := lockWriter(path, false)
	if e != nil {
		if statErr == nil && errors.Is(e, ErrInUse) {
			return nil, errors.Join(fs.ErrExist, e)
		}
		return nil, e
	}
	e = os.Mkdir(path, 0700)
	created := e == nil
	if errors.Is(e, fs.ErrExist) {
		var entries []os.DirEntry
		entries, e = os.ReadDir(path)
		if e == nil && len(entries) > 0 {
			e = fmt.Errorf("initialize nonempty disk directory %q: %w", path, fs.ErrExist)
		}
	}
	if e != nil {
		lock.Close()
		return nil, e
	}
	d := &directory{path: path, lock: lock, extent: extentSize, gen: generation{path: filepath.Join(path, ".kwsnap")}, size: t.size, handles: make(map[int64]*os.File)}
	failed := true
	defer func() {
		if failed {
			for _, index := range t.indices {
				off := index * t.block
				last := (off + t.block - 1) / extentSize
				for j := off / extentSize; j <= last; j++ {
					if f := d.handles[j]; f != nil {
						f.Close()
						delete(d.handles, j)
					}
					os.Remove(d.extentPath(j))
				}
			}
			os.Remove(filepath.Join(path, "meta"))
			if created {
				os.Remove(path)
			}
			d.Close()
		}
	}()
	if e = t.apply(d); e != nil {
		return nil, e
	}
	if e = d.Sync(); e != nil {
		return nil, e
	}
	h, e := newDirectoryHeader(t.size).write(path)
	if e != nil {
		return nil, e
	}
	d.header = &h
	if e = syncDir(path); e != nil {
		return nil, e
	}
	if e = syncDir(filepath.Dir(path)); e != nil {
		return nil, e
	}
	d.gen.Gen = 0
	d.gen.dirty = false
	failed = false
	return d, nil
}
func (d *directory) Size() int64  { return d.size }
func (*directory) ReadOnly() bool { return false }
func (d *directory) open(i int64, create bool) (*os.File, error) {
	if f := d.handles[i]; f != nil {
		return f, nil
	}
	if len(d.handles) >= 64 {
		for j, f := range d.handles {
			if e := f.Sync(); e != nil {
				return nil, e
			}
			e := f.Close()
			delete(d.handles, j)
			if e != nil {
				return nil, e
			}
			break
		}
	}
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	f, e := os.OpenFile(d.extentPath(i), flags, 0600)
	if !create && errors.Is(e, fs.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	d.handles[i] = f
	return f, nil
}
func (d *directory) transfer(b []byte, off int64, write bool) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, fs.ErrClosed
	}
	if off < 0 {
		return 0, fs.ErrInvalid
	}
	if len(b) == 0 {
		return 0, nil
	}
	if write {
		if e := checkRange(d.size, off, int64(len(b))); e != nil {
			return 0, e
		}
	}
	if write {
		if e := d.markWrite(); e != nil {
			return 0, e
		}
	}
	n := 0
	for n < len(b) && off < d.size {
		i, at := off/d.extent, off%d.extent
		k := int(min(int64(len(b)-n), d.extent-at, d.size-off))
		p := b[n : n+k]
		f, e := d.open(i, write)
		if e != nil {
			return n, e
		}
		if write {
			written, e := f.WriteAt(p, at)
			if e != nil {
				return n + written, e
			}
		} else if f == nil {
			clear(p)
		} else {
			got, e := f.ReadAt(p, at)
			if e != nil && e != io.EOF {
				return n + got, e
			}
			clear(p[got:])
		}
		off += int64(k)
		n += k
	}
	if n < len(b) {
		return n, io.EOF
	}
	return n, nil
}
func (d *directory) ReadAt(b []byte, off int64) (int, error)  { return d.transfer(b, off, false) }
func (d *directory) WriteAt(b []byte, off int64) (int, error) { return d.transfer(b, off, true) }
func (d *directory) Sync() error                              { d.mu.Lock(); defer d.mu.Unlock(); return d.syncLocked() }
func (d *directory) syncLocked() error {
	if d.closed {
		return fs.ErrClosed
	}
	for _, f := range d.handles {
		if e := f.Sync(); e != nil {
			return e
		}
	}
	return syncDir(d.path)
}
func (d *directory) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	var err error
	for _, f := range d.handles {
		err = errors.Join(err, f.Close())
	}
	d.handles = nil
	if d.lock != nil {
		err = errors.Join(err, d.lock.Close())
		d.lock = nil
	}
	return err
}
func (d *directory) Discard(off, n int64) error { return d.WriteZeroes(off, n) }
func (d *directory) WriteZeroes(off, n int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return fs.ErrClosed
	}
	if e := checkRange(d.size, off, n); e != nil {
		return e
	}
	if n > 0 {
		if e := d.markWrite(); e != nil {
			return e
		}
	}
	for n > 0 {
		i, at := off/d.extent, off%d.extent
		eff := min(d.extent, d.size-i*d.extent)
		k := min(n, eff-at)
		if at == 0 && k == eff {
			if f := d.handles[i]; f != nil {
				delete(d.handles, i)
				if e := f.Close(); e != nil {
					return e
				}
			}
			e := os.Remove(d.extentPath(i))
			if e != nil && !errors.Is(e, fs.ErrNotExist) {
				return e
			}
		} else {
			f, e := d.open(i, false)
			if e != nil {
				return e
			}
			if f != nil {
				st, e := f.Stat()
				if e != nil {
					return e
				}
				existing := min(k, st.Size()-at)
				if existing > 0 {
					if e := zeroRange(f, at, existing); e != nil {
						return fmt.Errorf("zero extent %d: %w", i, e)
					}
				}
			}
		}
		n -= k
		off += k
	}
	return nil
}
