// Package shm maps guest shmem exports through the kwshm device.
package shm

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync"

	"github.com/tetratelabs/wazero/api"
)

type Info struct {
	ID         uint32 `json:"id"`
	Size       int64  `json:"size"`
	Pages      uint32 `json:"pages"`
	Generation uint32 `json:"generation"`
	Writable   bool   `json:"writable"`
	Guest      bool   `json:"guest"`
}
type export struct {
	Info    Info     `json:"info"`
	Offsets []uint64 `json:"runOff"`
	Addrs   []uint32 `json:"runAddr"`
	Lengths []uint64 `json:"runLen"`
}
type State struct {
	Exports []export `json:"exports"`
	Next    uint32   `json:"nextTag"`
}
type req struct {
	msg      [280]byte
	response chan int32
}
type Device struct {
	mu      sync.Mutex
	memory  api.Memory
	raise   func(uint32)
	next    uint32
	queue   []*req
	pending map[uint32]*req
	exports map[uint32]*export
	done    chan struct{}
}

func New() *Device {
	return &Device{next: 1, exports: map[uint32]*export{}, pending: map[uint32]*req{}, done: make(chan struct{})}
}
func (d *Device) SetIRQ(f func(uint32))   { d.mu.Lock(); d.raise = f; d.mu.Unlock() }
func (d *Device) BindMemory(m api.Memory) { d.mu.Lock(); d.memory = m; d.mu.Unlock() }
func (d *Device) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	select {
	case <-d.done:
		return nil
	default:
		close(d.done)
	}
	clear(d.exports)
	clear(d.pending)
	d.queue = nil
	d.memory = nil
	return nil
}
func (d *Device) Call(_ context.Context, name string, m api.Memory, a []uint64) (uint64, bool) {
	if !strings.HasPrefix(name, "wasm_driver_shm_") {
		return 0, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch name {
	case "wasm_driver_shm_init":
		if a[0] != 280 {
			return uint64(^uint32(21)), true
		}
	case "wasm_driver_shm_request":
		if len(d.queue) == 0 {
			return 0, true
		}
		r := d.queue[0]
		n := min(a[1], uint64(len(r.msg)))
		if a[0] > 0xffffffff || !m.Write(uint32(a[0]), r.msg[:n]) {
			return 0, true
		}
		d.queue = d.queue[1:]
		return n, true
	case "wasm_driver_shm_attach":
		id, n := uint32(a[0]), a[5]
		if a[4] > 0xffffffff || n > 1<<20 || a[3] > n*4096 {
			return 0, true
		}
		b, ok := m.Read(uint32(a[4]), uint32(n*4))
		if !ok {
			return 0, true
		}
		e := &export{Info: Info{ID: id, Size: int64(a[3]), Pages: uint32(n), Generation: uint32(a[2]), Writable: a[1]&1 != 0, Guest: a[1]&2 != 0}}
		for i := uint64(0); i < n; i++ {
			addr := binary.LittleEndian.Uint32(b[4*i:])
			if addr%4096 != 0 || uint64(addr)+4096 > uint64(m.Size()) {
				return 0, true
			}
			k := len(e.Addrs) - 1
			if k >= 0 && uint64(addr) == uint64(e.Addrs[k])+e.Lengths[k] {
				e.Lengths[k] += 4096
			} else {
				e.Addrs = append(e.Addrs, addr)
				e.Offsets = append(e.Offsets, i*4096)
				e.Lengths = append(e.Lengths, 4096)
			}
		}
		d.exports[id] = e
	case "wasm_driver_shm_detach":
		delete(d.exports, uint32(a[0]))
	case "wasm_driver_shm_reply":
		tag := uint32(a[0])
		if r := d.pending[tag]; r != nil {
			delete(d.pending, tag)
			r.response <- int32(a[1])
		}
	default:
		return 0, false
	}
	return 0, true
}
func (d *Device) request(ctx context.Context, op, id, flags uint32, size int64, name string) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if size < 0 || len(name) > 255 || strings.IndexByte(name, 0) >= 0 {
		return 0, fs.ErrInvalid
	}
	d.mu.Lock()
	select {
	case <-d.done:
		d.mu.Unlock()
		return 0, fs.ErrClosed
	default:
	}
	r := &req{response: make(chan int32, 1)}
	tag := d.next
	d.next++
	if d.next == 0 {
		d.next = 1
	}
	le := binary.LittleEndian
	le.PutUint32(r.msg[:], op)
	le.PutUint32(r.msg[4:], tag)
	le.PutUint32(r.msg[8:], id)
	le.PutUint32(r.msg[12:], flags)
	le.PutUint64(r.msg[16:], uint64(size))
	copy(r.msg[24:], name)
	d.queue = append(d.queue, r)
	d.pending[tag] = r
	raise := d.raise
	d.mu.Unlock()
	if raise != nil {
		raise(7)
	}
	select {
	case v := <-r.response:
		if v < 0 {
			return 0, fmt.Errorf("kwshm operation %d: guest errno %d", op, -v)
		}
		return uint32(v), nil
	case <-ctx.Done():
		d.mu.Lock()
		delete(d.pending, tag)
		d.queue = slices.DeleteFunc(d.queue, func(other *req) bool { return r == other })
		d.mu.Unlock()
		return 0, ctx.Err()
	case <-d.done:
		return 0, fs.ErrClosed
	}
}

type File struct {
	d  *Device
	ID uint32
}

func (d *Device) OpenID(id uint32) (*File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.exports[id] == nil {
		return nil, fs.ErrNotExist
	}
	return &File{d, id}, nil
}
func (d *Device) Open(ctx context.Context, name string) (*File, error) {
	id, e := d.request(ctx, 1, 0, 0, 0, name)
	if e != nil {
		return nil, e
	}
	return d.OpenID(id)
}
func (d *Device) Create(ctx context.Context, name string, size int64, mode fs.FileMode) (*File, error) {
	id, e := d.request(ctx, 2, 0, uint32(mode.Perm()), size, name)
	if e != nil {
		return nil, e
	}
	return d.OpenID(id)
}
func (f *File) Info() (Info, error) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	e := f.d.exports[f.ID]
	if e == nil {
		return Info{}, fs.ErrNotExist
	}
	return e.Info, nil
}
func (f *File) Refresh(ctx context.Context, force bool) error {
	var flag uint32
	if force {
		flag = 1
	}
	_, err := f.d.request(ctx, 3, f.ID, flag, 0, "")
	return err
}
func (f *File) Stale(ctx context.Context) (bool, error) {
	n, err := f.d.request(ctx, 4, f.ID, 0, 0, "")
	return n == 1, err
}
func (f *File) Release(ctx context.Context) error {
	_, err := f.d.request(ctx, 5, f.ID, 0, 0, "")
	return err
}
func (f *File) ReadAt(b []byte, off int64) (int, error)  { return f.transfer(b, off, false) }
func (f *File) WriteAt(b []byte, off int64) (int, error) { return f.transfer(b, off, true) }
func (f *File) transfer(b []byte, off int64, write bool) (int, error) {
	d := f.d
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.exports[f.ID]
	if e == nil || d.memory == nil {
		return 0, fs.ErrClosed
	}
	if write && !e.Info.Writable {
		return 0, fs.ErrPermission
	}
	if off < 0 {
		return 0, fs.ErrInvalid
	}
	if write && (off > e.Info.Size || int64(len(b)) > e.Info.Size-off) {
		return 0, io.ErrShortWrite
	}
	want := len(b)
	for i, base := range e.Offsets {
		if len(b) == 0 || off >= e.Info.Size {
			break
		}
		if uint64(off) >= base+e.Lengths[i] {
			continue
		}
		start := uint64(off) - base
		n := min(uint64(len(b)), e.Lengths[i]-start, uint64(e.Info.Size-off))
		buf, ok := d.memory.Read(e.Addrs[i]+uint32(start), uint32(n))
		if !ok {
			return want - len(b), fs.ErrInvalid
		}
		if write {
			copy(buf, b[:n])
		} else {
			copy(b[:n], buf)
		}
		b = b[n:]
		off += int64(n)
	}
	if len(b) > 0 {
		return want - len(b), io.EOF
	}
	return want, nil
}
func (d *Device) Snapshot() (State, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.pending) != 0 || len(d.queue) != 0 {
		return State{}, errors.New("kwshm request pending")
	}
	state := State{Next: d.next, Exports: make([]export, 0, len(d.exports))}
	for _, e := range d.exports {
		state.Exports = append(state.Exports, *e)
	}
	return state, nil
}
func (d *Device) Restore(s State, memSize uint64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.next = max(s.Next, 1)
	for _, e := range s.Exports {
		n := len(e.Addrs)
		if len(e.Lengths) != n || len(e.Offsets) != n || e.Info.Size < 0 || d.exports[e.Info.ID] != nil {
			return errors.New("invalid kwshm export")
		}
		var size uint64
		for i, addr := range e.Addrs {
			length := e.Lengths[i]
			if length == 0 || length%4096 != 0 || e.Offsets[i] != size || uint64(addr) > memSize || length > memSize-uint64(addr) {
				return errors.New("invalid kwshm page range")
			}
			size += length
		}
		if size != uint64(e.Info.Pages)*4096 || uint64(e.Info.Size) > size {
			return errors.New("invalid kwshm page count")
		}
		d.exports[e.Info.ID] = &e
	}
	return nil
}
