// Package disk provides 512-byte-sector block devices for kwblk.
package disk

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"

	"sync"
)

type Device interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
	Size() int64
	ReadOnly() bool
	Sync() error
	Discard(off, n int64) error
	WriteZeroes(off, n int64) error
}

type readOnly struct {
	reader io.ReaderAt
	size   int64
}

func ReadOnlyReader(r io.ReaderAt, size int64) Device { return &readOnly{r, size} }
func ReadOnlyBytes(b []byte) Device                   { return ReadOnlyReader(bytes.NewReader(b), int64(len(b))) }
func (d *readOnly) Size() int64                       { return d.size }
func (*readOnly) ReadOnly() bool                      { return true }
func (*readOnly) Close() error                        { return nil }
func (*readOnly) Sync() error                         { return nil }
func (*readOnly) WriteAt([]byte, int64) (int, error)  { return 0, fs.ErrPermission }
func (*readOnly) Discard(int64, int64) error          { return fs.ErrPermission }
func (*readOnly) WriteZeroes(int64, int64) error      { return fs.ErrPermission }
func (d *readOnly) ReadAt(b []byte, off int64) (int, error) {
	return boundedRead(d.reader, d.size, b, off)
}

func boundedRead(r io.ReaderAt, size int64, b []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fs.ErrInvalid
	}
	if len(b) == 0 {
		return 0, nil
	}
	if off >= size {
		return 0, io.EOF
	}
	window := b[:min(int64(len(b)), size-off)]
	n, err := r.ReadAt(window, off)
	if n < len(b) && err == nil {
		err = io.EOF
	}
	return n, err
}
func checkRange(size, off, n int64) error {
	if off < 0 || n < 0 || off > size || n > size-off {
		return fs.ErrInvalid
	}
	return nil
}

type fileDisk struct {
	lock *os.File
	mu   sync.Mutex
	gen  generation
	f    *os.File
	size int64
	ro   bool
}

func OpenFile(path string, readOnly bool) (Device, error) {
	var lock *os.File
	var e error
	if !readOnly {
		if path, e = diskPath(path); e != nil {
			return nil, e
		}
		lock, e = lockWriter(path, false)
		if e != nil {
			return nil, e
		}
	}
	d, e := openFile(path, readOnly, lock)
	if e != nil && lock != nil {
		lock.Close()
	}
	return d, e
}
func openFile(path string, readOnly bool, lock *os.File) (Device, error) {
	flag := os.O_RDWR
	if readOnly {
		flag = os.O_RDONLY
	}
	f, e := os.OpenFile(path, flag, 0)
	if e != nil {
		return nil, e
	}
	st, e := f.Stat()
	if e != nil {
		f.Close()
		return nil, e
	}
	if !st.Mode().IsRegular() || st.Size()%512 != 0 {
		f.Close()
		return nil, errors.New("disk image must be a regular file with whole sectors")
	}
	d := &fileDisk{lock: lock, f: f, size: st.Size(), ro: readOnly}
	if !readOnly {
		if e = tryLockData(f); e != nil {
			f.Close()
			return nil, e
		}
		d.gen, e = openGeneration(path + ".kwsnap")
		if e != nil {
			f.Close()
			return nil, e
		}
	}
	return d, nil
}
func (d *fileDisk) Size() int64                             { return d.size }
func (d *fileDisk) ReadOnly() bool                          { return d.ro }
func (d *fileDisk) ReadAt(b []byte, off int64) (int, error) { return boundedRead(d.f, d.size, b, off) }
func (d *fileDisk) WriteAt(b []byte, off int64) (int, error) {
	if d.ro {
		return 0, fs.ErrPermission
	}
	if err := checkRange(d.size, off, int64(len(b))); err != nil {
		return 0, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(b) > 0 {
		if e := d.gen.write(); e != nil {
			return 0, e
		}
	}
	return d.f.WriteAt(b, off)
}
func (d *fileDisk) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.f.Close()
	if d.lock != nil {
		e = errors.Join(e, d.lock.Close())
		d.lock = nil
	}
	return e
}
func (d *fileDisk) Sync() error {
	if d.ro {
		return nil
	}
	return d.f.Sync()
}
func (d *fileDisk) Discard(off, n int64) error { return d.WriteZeroes(off, n) }
func (d *fileDisk) WriteZeroes(off, n int64) error {
	if d.ro {
		return fs.ErrPermission
	}
	if e := checkRange(d.size, off, n); e != nil {
		return e
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if n > 0 {
		if e := d.gen.write(); e != nil {
			return e
		}
	}
	return zeroRange(d.f, off, n)
}
func zeroRange(f *os.File, off, n int64) error {
	if n == 0 {
		return nil
	}
	if err := punch(f, off, n); err == nil {
		return nil
	}
	var zero [64 * 1024]byte
	for n > 0 {
		k := min(n, int64(len(zero)))
		if _, err := f.WriteAt(zero[:k], off); err != nil {
			return err
		}
		off += k
		n -= k
	}
	return nil
}
