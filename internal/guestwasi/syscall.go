package guestwasi

import (
	"context"
	"crypto/rand"
	"math"
	"runtime"
	"time"

	"github.com/tetratelabs/wazero/api"
)

type request []byte

func (r request) u32(v uint64) request { return le.AppendUint32(r, uint32(v)) }
func (r request) u64(v uint64) request { return le.AppendUint64(r, v) }
func (r request) str(v []byte) request { return append(r.u32(uint64(len(v))), v...) }

type wasiErr int

func (w wasiErr) Error() string { return "WASI syscall failed" }
func die(n int)                 { panic(wasiErr(n)) }
func mem(m api.Memory, ptr, size uint64) []byte {
	if ptr > math.MaxUint32 || size > math.MaxUint32 {
		die(21)
	}
	v, ok := m.Read(uint32(ptr), uint32(size))
	if !ok {
		die(21)
	}
	return v
}
func (g *guest) rpc(op uint32, b []byte) []byte {
	if e := writeFrame(g.conn, op, b); e != nil {
		die(29)
	}
	select {
	case rep := <-g.replies:
		if e := le.Uint32(rep); e != 0 {
			if v := errnos[e]; v != 0 {
				die(v)
			}
			die(29)
		}
		return rep[4:]
	case <-g.ctx.Done():
		die(29)
		return nil
	}
}

var errnos = map[uint32]int{1: 63, 2: 44, 3: 71, 4: 27, 5: 29, 6: 60, 7: 1, 8: 45, 9: 8, 10: 12, 11: 6, 12: 48, 13: 2, 14: 21, 16: 10, 17: 20, 18: 75, 19: 43, 20: 54, 21: 31, 22: 28, 23: 41, 24: 33, 25: 59, 26: 74, 27: 22, 28: 51, 29: 70, 30: 69, 31: 34, 32: 64, 33: 18, 34: 68, 35: 16, 36: 37, 37: 46, 38: 52, 39: 55, 40: 32, 42: 49, 43: 24, 61: 29, 67: 47, 71: 65, 72: 36, 74: 9, 75: 61, 84: 25, 88: 57, 89: 17, 90: 35, 91: 67, 92: 50, 93: 66, 94: 58, 95: 58, 97: 5, 98: 3, 99: 4, 100: 38, 101: 40, 102: 39, 103: 13, 104: 15, 105: 42, 106: 30, 107: 53, 110: 73, 111: 14, 112: 23, 113: 23, 114: 7, 115: 26, 116: 72, 122: 19, 125: 11, 130: 62, 131: 56}

func fileType(mode uint32) byte {
	switch mode & 0170000 {
	case 0060000:
		return 1
	case 0020000:
		return 2
	case 0040000:
		return 3
	case 0100000:
		return 4
	case 0140000:
		return 6
	case 0120000:
		return 7
	}
	return 0
}
func (g *guest) now(id uint64) uint64 {
	elapsed := uint64(time.Since(g.base))
	switch id {
	case 0:
		return g.realtime + elapsed
	case 1:
		return g.monotonic + elapsed
	case 2, 3:
		return elapsed
	default:
		die(28)
		return 0
	}
}
func openFlags(f uint64) uint64 {
	var v uint64
	if f&1 != 0 {
		v |= 0x400
	}
	if f&2 != 0 {
		v |= 0x1000
	}
	if f&4 != 0 {
		v |= 0x800
	}
	if f&24 != 0 {
		v |= 0x101000
	}
	return v
}

func (g *guest) call(ctx context.Context, mod api.Module, name string, p0 bool, a []uint64) {
	defer func() {
		if v := recover(); v != nil {
			if e, ok := v.(wasiErr); ok {
				a[0] = uint64(e)
				return
			}
			panic(v)
		}
	}()
	m := mod.Memory()
	p := func(i int) []byte { return mem(m, a[i], a[i+1]) }
	u32 := func(idx int, v uint32) { le.PutUint32(mem(m, a[idx], 4), v) }
	u64 := func(idx int, v uint64) { le.PutUint64(mem(m, a[idx], 8), v) }
	scalar := func(op uint32, r request, idx int) { u32(idx, le.Uint32(g.rpc(op, r))) }
	counted := func(op uint32, r request, i, idx int) { n := copy(p(i), g.rpc(op, r)); u32(idx, uint32(n)) }
	fd := func() request { return request(nil).u32(a[0]) }
	switch name {
	case "thread-spawn":
		defer func() {
			if v := recover(); v != nil {
				if e, ok := v.(wasiErr); ok {
					a[0] = uint64(uint32(-int32(e)))
					return
				}
				panic(v)
			}
		}()
		a[0] = uint64(le.Uint32(g.rpc(43, request(nil).u32(a[0]))))
		return
	case "proc_exit":
		mod.CloseWithExitCode(ctx, uint32(a[0]))
		return
	case "sched_yield":
		runtime.Gosched()
	case "fd_advise", "fd_fdstat_set_rights":
	case "args_get", "environ_get", "args_sizes_get", "environ_sizes_get":
		list := g.args
		if name == "environ_get" || name == "environ_sizes_get" {
			list = g.env
		}
		if name == "environ_get" || name == "args_get" {
			at := a[1]
			for i, v := range list {
				le.PutUint32(mem(m, a[0]+uint64(i)*4, 4), uint32(at))
				b := mem(m, at, uint64(len(v)+1))
				copy(b, v)
				b[len(v)] = 0
				at += uint64(len(b))
			}
		} else {
			var n uint32
			for _, v := range list {
				n += uint32(len(v) + 1)
			}
			u32(0, uint32(len(list)))
			u32(1, n)
		}
	case "random_get":
		rand.Read(p(0))
	case "clock_time_get":
		u64(2, g.now(a[0]))
	case "clock_res_get":
		if a[0] > 3 {
			die(28)
		}
		u64(1, 1)
	case "fd_prestat_get", "fd_prestat_dir_name":
		v, ok := g.preopen[uint32(a[0])]
		if !ok {
			die(8)
		}
		if name == "fd_prestat_get" {
			b := mem(m, a[1], 8)
			le.PutUint32(b, 0)
			le.PutUint32(b[4:], uint32(len(v)))
		} else {
			if a[2] < uint64(len(v)) {
				die(37)
			}
			copy(p(1), v)
		}
	case "fd_write", "fd_read", "fd_pread", "fd_pwrite", "sock_send", "sock_recv":
		g.iov(m, name, a)
	case "fd_close":
		g.rpc(21, fd())
		delete(g.preopen, uint32(a[0]))
	case "fd_renumber":
		g.rpc(38, fd().u32(a[1]))
		if a[0] != a[1] {
			x, ok := g.preopen[uint32(a[0])]
			delete(g.preopen, uint32(a[0]))
			delete(g.preopen, uint32(a[1]))
			if ok {
				g.preopen[uint32(a[1])] = x
			}
		}
	case "fd_seek":
		w := a[2]
		if w > 2 {
			die(28)
		}
		if p0 {
			w = (w + 1) % 3
		}
		u64(3, le.Uint64(g.rpc(20, fd().u32(w).u64(a[1]))))
	case "fd_tell":
		u64(1, le.Uint64(g.rpc(20, fd().u32(1).u64(0))))
	case "fd_fdstat_get":
		res := g.rpc(23, fd())
		if len(res) < 16 {
			die(29)
		}
		b := mem(m, a[1], 24)
		clear(b)
		b[0] = fileType(le.Uint32(res))
		sotype := le.Uint32(res[12:])
		if b[0] == 6 && sotype == 2 {
			b[0] = 5
		}
		fl := le.Uint32(res[4:])
		var flags uint16
		if fl&0x400 != 0 {
			flags |= 1
		}
		if fl&0x1000 != 0 {
			flags |= 2
		}
		if fl&0x800 != 0 {
			flags |= 4
		}
		if fl&0x101000 == 0x101000 {
			flags |= 16
		}
		le.PutUint16(b[2:], flags)
		all := uint64(1<<30 - 1)
		base, inherit := all, all
		if b[0] == 5 || b[0] == 6 {
			base = 1<<1 | 1<<3 | 1<<6 | 1<<21 | 1<<27 | 1<<28 | 1<<29
			inherit = base
		} else if le.Uint32(res[8:]) != 0 {
			base &^= 1<<2 | 1<<5
		}
		le.PutUint64(b[8:], base)
		le.PutUint64(b[16:], inherit)
	case "fd_fdstat_set_flags":
		if a[1]&^31 != 0 {
			die(28)
		}
		g.rpc(24, fd().u32(openFlags(a[1])))
	case "path_open":
		var flags uint64
		if a[4]&2 != 0 {
			flags |= 0x10000
		} else if a[5]&64 != 0 {
			flags = 1
			if a[5]&2 != 0 {
				flags = 2
			}
		}
		if a[4]&1 != 0 {
			flags |= 64
		}
		if a[4]&4 != 0 {
			flags |= 128
		}
		if a[4]&8 != 0 {
			flags |= 512
		}
		if a[1]&1 == 0 {
			flags |= 0x20000
		}
		scalar(25, append(fd().u32(flags|openFlags(a[7])), p(2)...), 8)
	case "fd_filestat_get", "path_filestat_get":
		r := fd()
		op := uint32(22)
		idx := 1
		if name == "path_filestat_get" {
			fl := uint64(0)
			if a[1]&1 == 0 {
				fl = 256
			}
			r = append(r.u32(fl), p(2)...)
			op = 26
			idx = 4
		}
		res := g.rpc(op, r)
		if len(res) < 60 {
			die(29)
		}
		size := uint64(64)
		if p0 {
			size = 56
		}
		b := mem(m, a[idx], size)
		clear(b)
		copy(b[:16], res[:16])
		b[16] = fileType(le.Uint32(res[56:]))
		i := 32
		if p0 {
			le.PutUint32(b[20:], uint32(min(le.Uint64(res[16:]), math.MaxUint32)))
			i = 24
		} else {
			copy(b[24:], res[16:24])
		}
		copy(b[i:], res[24:56])
	case "fd_readdir":
		counted(27, fd().u32(a[2]).u64(a[3]), 1, 4)
	case "path_readlink":
		counted(31, append(fd(), p(1)...), 3, 5)
	case "path_create_directory":
		g.rpc(28, append(fd(), p(1)...))
	case "path_remove_directory", "path_unlink_file":
		flags := uint64(0)
		if name == "path_remove_directory" {
			flags = 512
		}
		g.rpc(29, append(fd().u32(flags), p(1)...))
	case "path_rename":
		g.rpc(30, fd().u32(a[3]).str(p(1)).str(p(4)))
	case "path_link":
		fl := uint64(0)
		if a[1]&1 != 0 {
			fl = 1024
		}
		g.rpc(36, fd().u32(a[4]).u32(fl).str(p(2)).str(p(5)))
	case "path_symlink":
		g.rpc(32, request(nil).u32(a[2]).str(p(0)).str(p(3)))
	case "fd_filestat_set_size":
		g.rpc(33, fd().u64(a[1]))
	case "fd_datasync", "fd_sync":
		fl := uint64(0)
		if name == "fd_datasync" {
			fl = 1
		}
		g.rpc(34, fd().u32(fl))
	case "fd_allocate":
		g.rpc(44, fd().u64(a[1]).u64(a[2]))
	case "fd_filestat_set_times", "path_filestat_set_times":
		op := 1
		fl := uint64(0)
		var path []byte
		if name == "path_filestat_set_times" {
			op = 4
			if a[1]&1 == 0 {
				fl = 256
			}
			path = p(2)
			if len(path) == 0 {
				die(44)
			}
		}
		as, ms, flags := a[op], a[op+1], a[op+2]
		if flags&2 != 0 {
			as = math.MaxUint64
		} else if flags&1 == 0 {
			as = math.MaxUint64 - 1
		}
		if flags&8 != 0 {
			ms = math.MaxUint64
		} else if flags&4 == 0 {
			ms = math.MaxUint64 - 1
		}
		g.rpc(35, append(fd().u32(fl).u64(as).u64(ms), path...))
	case "sock_accept":
		if a[1]&^4 != 0 {
			die(28)
		}
		scalar(39, fd().u32(openFlags(a[1])), 2)
	case "sock_shutdown":
		if a[1] == 0 || a[1] > 3 {
			die(28)
		}
		g.rpc(42, fd().u32(a[1]))
	case "poll_oneoff":
		g.poll(m, p0, a)
	default:
		die(52)
	}
	if len(a) > 0 {
		a[0] = 0
	}
}

func (g *guest) iov(m api.Memory, name string, a []uint64) {
	iovs := mem(m, a[1], a[2]*8)
	var chunks [][]byte
	var size uint64
	for i := 0; i < len(iovs) && size < 64<<20-8; i += 8 {
		length := min(uint64(le.Uint32(iovs[i+4:])), (64<<20-8)-size)
		chunks = append(chunks, mem(m, uint64(le.Uint32(iovs[i:])), length))
		size += length
	}
	r := request(nil).u32(a[0])
	out := 3
	switch name {
	case "fd_write", "fd_pwrite", "sock_send":
		op := uint32(18)
		if name == "fd_pwrite" {
			op = 19
			r = r.u64(a[3])
			out = 4
		}
		if name == "sock_send" {
			op = 41
			r = r.u32(a[3])
			out = 4
		}
		for _, b := range chunks {
			r = append(r, b...)
		}
		n := le.Uint32(g.rpc(op, r))
		le.PutUint32(mem(m, a[out], 4), n)
	default:
		op := uint32(16)
		r = r.u32(size)
		if name == "fd_pread" {
			op = 17
			r = r.u64(a[3])
			out = 4
		}
		if name == "sock_recv" {
			if a[3]&^3 != 0 {
				die(28)
			}
			op = 40
			r = r.u32(a[3])
			out = 4
		}
		res := g.rpc(op, r)
		if op == 40 {
			le.PutUint16(mem(m, a[5], 2), uint16(le.Uint32(res)&1))
			res = res[4:]
		}
		n := 0
		for _, b := range chunks {
			n += copy(b, res[n:])
			if n == len(res) {
				break
			}
		}
		le.PutUint32(mem(m, a[out], 4), uint32(n))
	}
}
