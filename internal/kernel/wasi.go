package kernel

import (
	"context"
	"crypto/rand"
	"fmt"
	"path"
	"runtime"
	"time"

	"github.com/tetratelabs/wazero/api"
)

func read32(m api.Memory, p uint32) uint32 {
	v, ok := m.ReadUint32Le(p)
	if !ok {
		panic("WASI pointer outside guest memory")
	}
	return v
}
func read64(m api.Memory, p uint32) uint64 {
	v, ok := m.ReadUint64Le(p)
	if !ok {
		panic("WASI pointer outside guest memory")
	}
	return v
}
func view(m api.Memory, p, n uint32) []byte {
	b, ok := m.Read(p, n)
	if !ok {
		panic("WASI buffer outside guest memory")
	}
	return b
}
func (k *VM) clock(id uint32) uint64 {
	if id == 0 {
		return uint64(time.Now().UnixNano())
	}
	return uint64(time.Since(k.start))
}
func (k *VM) wasi(ctx context.Context, name string, a []uint64) uint64 {
	m := k.mem
	switch name {
	case "clock_time_get":
		if a[0] > 3 {
			return 28
		}
		if !k.shared || k.currentCPU(ctx).id == 0 {
			k.pollIRQ()
		}
		if ctx.Err() != nil {
			panic(stackDiscarded)
		}
		if len(k.jit.ready) > 0 {
			k.jit.drain(ctx)
		}
		m.WriteUint64Le(uint32(a[2]), k.clock(uint32(a[0])))
	case "random_get":
		if _, e := rand.Read(view(m, uint32(a[0]), uint32(a[1]))); e != nil {
			panic(e)
		}
	case "args_sizes_get":
		n := 0
		for _, p := range k.argv {
			n += len(p)
		}
		m.WriteUint32Le(uint32(a[0]), uint32(len(k.argv)))
		m.WriteUint32Le(uint32(a[1]), uint32(n))
	case "args_get":
		ptr, base := uint32(a[0]), uint32(a[1])
		for _, v := range k.argv {
			m.WriteUint32Le(ptr, base)
			m.Write(base, v)
			base += uint32(len(v))
			ptr += 4
		}
	case "fd_prestat_get":
		if a[0] != 3 {
			return 8
		}
		m.WriteUint32Le(uint32(a[1]), 0)
		m.WriteUint32Le(uint32(a[1])+4, 1)
	case "fd_prestat_dir_name":
		if a[0] != 3 {
			return 8
		}
		if a[2] > 0 {
			m.WriteByte(uint32(a[1]), '/')
		}
	case "path_open":
		if a[0] != 3 {
			return 8
		}
		if a[4]&9 != 0 {
			return 69
		}
		f := path.Clean("/" + string(view(m, uint32(a[2]), uint32(a[3]))))
		if f != "/initrd" || len(k.cfg.Initrd) == 0 {
			return 44
		}
		if a[4]&2 != 0 {
			return 54
		}
		fd := uint32(4)
		for {
			if _, exists := k.bootFiles[fd]; !exists {
				break
			}
			fd++
		}
		k.bootFiles[fd] = 0
		m.WriteUint32Le(uint32(a[8]), fd)
	case "fd_close":
		fd := uint32(a[0])
		if _, ok := k.bootFiles[fd]; !ok {
			return 8
		}
		delete(k.bootFiles, fd)
	case "fd_filestat_get":
		p := uint32(a[1])
		clear(view(m, p, 64))
		fd := uint32(a[0])
		switch {
		case fd < 3:
			m.WriteByte(p+16, 2)
		case fd == 3:
			m.WriteByte(p+16, 3)
		default:
			if _, ok := k.bootFiles[fd]; !ok {
				return 8
			}
			m.WriteByte(p+16, 4)
			m.WriteUint64Le(p+32, uint64(len(k.cfg.Initrd)))
		}
		m.WriteUint64Le(p+24, 1)
	case "fd_write", "fd_read":
		fd, iov, n := uint32(a[0]), uint32(a[1]), uint32(a[2])
		var total int
		for i := uint32(0); i < n; i++ {
			v := view(m, read32(m, iov), read32(m, iov+4))
			iov += 8
			var done int
			if name == "fd_write" {
				w := k.cfg.Stdout
				if fd == 2 {
					w = k.cfg.Stderr
				} else if fd != 1 {
					return 8
				}
				var err error
				if k.shared {
					k.consoleMu.Lock()
				}
				done, err = w.Write(v)
				if k.shared {
					k.consoleMu.Unlock()
				}
				if err != nil {
					panic(err)
				}
			} else if fd == 0 {
				k.inputMu.Lock()
				done, _ = k.input.Read(v)
				k.inputMu.Unlock()
			} else {
				off, ok := k.bootFiles[fd]
				if !ok {
					return 8
				}
				done = copy(v, k.cfg.Initrd[off:])
				k.bootFiles[fd] = off + done
			}
			total += done
			if done < len(v) {
				break
			}
		}
		m.WriteUint32Le(uint32(a[3]), uint32(total))
		if name == "fd_read" && fd == 0 && total == 0 && n > 0 {
			return 6
		}
	case "poll_oneoff":
		return k.poll(ctx, uint32(a[0]), uint32(a[1]), uint32(a[2]), uint32(a[3]))
	case "sched_yield":
		if !k.shared || k.currentCPU(ctx).id == 0 {
			k.pollIRQ()
		}
		if ctx.Err() != nil {
			panic(stackDiscarded)
		}
		runtime.Gosched()
	case "proc_exit":
		code := int(uint32(a[0]))
		var e error
		if code == 253 {
			e = fmt.Errorf("guest kernel panic")
		}
		k.finish(code, e)
		panic(stackDiscarded)
	default:
		panic("unsupported WASI import: " + name)
	}
	return 0
}

type subscription struct {
	user, deadline uint64
	tag            byte
	id             uint32
}

func (k *VM) poll(ctx context.Context, in, out, n, count uint32) uint64 {
	if n == 0 {
		return 28
	}
	m := k.mem
	var local [4]subscription
	subs := local[:0]
	for i := uint32(0); i < n; i++ {
		s := subscription{user: read64(m, in), tag: view(m, in+8, 1)[0], id: read32(m, in+16)}
		if s.tag == 0 {
			s.deadline = read64(m, in+24)
			flags, _ := m.ReadUint16Le(in + 40)
			if flags&1 == 0 {
				s.deadline += k.clock(s.id)
			}
		}
		subs = append(subs, s)
		in += 48
	}
	for tries := 0; ; tries++ {
		var ready uint32
		var min time.Duration = -1
		for _, s := range subs {
			var errno uint16
			var nbytes int
			switch s.tag {
			case 0:
				delta := int64(s.deadline) - int64(k.clock(s.id))
				if delta > 0 {
					if min < 0 || time.Duration(delta) < min {
						min = time.Duration(delta)
					}
					continue
				}
			case 1:
				if s.id == 0 {
					k.inputMu.Lock()
					nbytes = k.input.Len()
					k.inputMu.Unlock()
					if nbytes == 0 {
						continue
					}
				} else if pos, ok := k.bootFiles[s.id]; ok {
					nbytes = len(k.cfg.Initrd) - pos
				} else {
					errno = 8
				}
			case 2:
				if s.id != 1 && s.id != 2 {
					errno = 8
				}
			default:
				errno = 28
			}
			p := out + ready*32
			clear(view(m, p, 32))
			m.WriteUint64Le(p, s.user)
			m.WriteUint16Le(p+8, errno)
			m.WriteByte(p+10, s.tag)
			m.WriteUint64Le(p+16, uint64(nbytes))
			ready++
		}
		if ready > 0 || tries > 0 || k.pending.Load() != 0 {
			k.pollIRQ()
			m.WriteUint32Le(count, ready)
			return 0
		}
		if k.shared && (min < 0 || min > time.Millisecond) {
			min = time.Millisecond
		}
		var alarm <-chan time.Time
		var timer *time.Timer
		if min >= 0 {
			timer = time.NewTimer(min)
			alarm = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			panic(stackDiscarded)
		case <-k.wake:
		case <-alarm:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}
