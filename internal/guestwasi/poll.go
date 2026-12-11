package guestwasi

import (
	"math"
	"time"

	"github.com/tetratelabs/wazero/api"
)

func (g *guest) poll(m api.Memory, p0 bool, a []uint64) {
	type sub struct {
		id  uint64
		fd  uint32
		tag byte
		due uint64
	}
	type event struct {
		s          sub
		err, flags uint16
	}
	n := a[2]
	if n == 0 {
		die(28)
	}
	stride := uint64(48)
	clock := 16
	if p0 {
		stride = 56
		clock = 24
	}
	in := mem(m, a[0], n*stride)
	out := mem(m, a[1], n*32)
	var byFD, clocks []sub
	var events []event
	delay := uint64(math.MaxUint64)
	for i := uint64(0); i < n; i++ {
		b := in[i*stride:]
		s := sub{id: le.Uint64(b), tag: b[8]}
		switch s.tag {
		case 0:
			id := uint64(le.Uint32(b[clock:]))
			if id > 3 {
				events = append(events, event{s: s, err: 28})
				continue
			}
			t := le.Uint64(b[clock+8:])
			if le.Uint16(b[clock+24:])&1 != 0 {
				now := g.now(id)
				if t < now {
					t = 0
				} else {
					t -= now
				}
			}
			s.due = t
			delay = min(delay, t)
			clocks = append(clocks, s)
		case 1, 2:
			s.fd = le.Uint32(b[16:])
			byFD = append(byFD, s)
		default:
			die(28)
		}
	}
	if len(events) == 0 {
		if len(byFD) > 0 {
			timeout := uint64(math.MaxUint32)
			if delay != math.MaxUint64 {
				timeout = min((delay+999999)/1000000, math.MaxInt32)
			}
			r := request(nil).u32(timeout).u32(uint64(len(byFD)))
			for _, s := range byFD {
				fl := uint64(1)
				if s.tag == 2 {
					fl = 4
				}
				r = r.u32(uint64(s.fd)).u32(fl)
			}
			res := g.rpc(37, r)
			for i, s := range byFD {
				flags := le.Uint32(res[i*4:])
				if flags != 0 {
					e := event{s: s}
					if flags&8 != 0 {
						e.err = 29
					} else if flags&32 != 0 {
						e.err = 8
					} else if flags&16 != 0 {
						e.flags = 1
					}
					events = append(events, e)
				}
			}
		} else if delay > 0 {
			t := time.NewTimer(time.Duration(min(delay, math.MaxInt64)))
			defer t.Stop()
			select {
			case <-t.C:
			case <-g.ctx.Done():
				die(29)
			}
		}
		if len(events) == 0 {
			for _, s := range clocks {
				if s.due <= delay {
					events = append(events, event{s: s})
				}
			}
		}
	}
	for i, e := range events {
		b := out[i*32 : i*32+32]
		clear(b)
		le.PutUint64(b, e.s.id)
		le.PutUint16(b[8:], e.err)
		b[10] = e.s.tag
		le.PutUint16(b[24:], e.flags)
	}
	le.PutUint32(mem(m, a[3], 4), uint32(len(events)))
}
