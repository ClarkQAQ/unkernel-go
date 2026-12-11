package virgl

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type Server struct {
	listener net.Listener
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	links    map[net.Conn]bool
	wg       sync.WaitGroup
	clients  atomic.Int32
}

func (r *Renderer) Listen(l net.Listener) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{listener: l, ctx: ctx, cancel: cancel, links: map[net.Conn]bool{}}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			s.mu.Lock()
			if ctx.Err() != nil {
				s.mu.Unlock()
				c.Close()
				return
			}
			s.links[c] = true
			s.wg.Add(1)
			s.mu.Unlock()
			go func() {
				defer s.wg.Done()
				defer func() { c.Close(); s.mu.Lock(); delete(s.links, c); s.mu.Unlock() }()
				if e := r.bridge(s, c); e != nil && e != io.EOF && ctx.Err() == nil {
					slog.Debug("virgl bridge closed", "error", e)
				}
			}()
		}
	}()
	return s
}

// Clients counts live vtest connections multiplexed over the bridge.
func (s *Server) Clients() int { return int(s.clients.Load()) }
func (s *Server) Close() error {
	s.cancel()
	s.listener.Close()
	s.mu.Lock()
	for c := range s.links {
		c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
	return nil
}
func writeFrame(w io.Writer, id uint32, typ byte, p []byte) error {
	var h [9]byte
	binary.LittleEndian.PutUint32(h[:], uint32(5+len(p)))
	binary.LittleEndian.PutUint32(h[4:], id)
	h[8] = typ
	bufs := net.Buffers{h[:], p}
	_, e := bufs.WriteTo(w)
	return e
}
func (r *Renderer) bridge(s *Server, c net.Conn) error {
	ctx := s.ctx
	ids := map[uint32]uint32{}
	closeClient := func(id uint32) {
		native, ok := ids[id]
		if !ok {
			return
		}
		delete(ids, id)
		s.clients.Add(-1)
		r.run(context.Background(), func(st *session) error {
			wasmCall(context.Background(), st.m, "kw_virgl_close", uint64(native))
			return nil
		})
	}
	defer func() {
		for id := range ids {
			closeClient(id)
		}
	}()
	if e := writeFrame(c, 0, 4, nil); e != nil {
		return e
	}
	var h [9]byte
	for {
		if _, e := io.ReadFull(c, h[:]); e != nil {
			return e
		}
		n, id, typ := binary.LittleEndian.Uint32(h[:]), binary.LittleEndian.Uint32(h[4:]), h[8]
		if n < 5 || n > 512<<20 {
			return fmt.Errorf("invalid vtest frame size: %d", n)
		}
		payload := make([]byte, int(n)-5)
		if _, e := io.ReadFull(c, payload); e != nil {
			return e
		}
		native, exists := ids[id]
		switch typ {
		case 1:
			if exists {
				continue
			}
			e := r.run(ctx, func(st *session) error {
				ret := int32(wasmCall(ctx, st.m, "kw_virgl_open", 1))
				if ret <= 0 {
					return fmt.Errorf("opening vtest client: %d", ret)
				}
				native = uint32(ret)
				return nil
			})
			if e != nil {
				if e = writeFrame(c, id, 3, []byte(e.Error())); e != nil {
					return e
				}
				continue
			}
			ids[id] = native
			s.clients.Add(1)
		case 2:
			if !exists {
				continue
			}
			for poll := false; ; poll = true {
				var reply []byte
				var status int32
				e := r.run(ctx, func(st *session) error {
					if poll {
						wasmCall(ctx, st.m, "kw_virgl_poll")
						status = int32(wasmCall(ctx, st.m, "kw_virgl_state", uint64(native)))
					} else {
						p := heapAlloc(ctx, st.m, uint32(len(payload)))
						defer wasmCall(ctx, st.m, "free", uint64(p))
						st.m.Memory().Write(p, payload)
						status = int32(wasmCall(ctx, st.m, "kw_virgl_feed", uint64(native), uint64(p), uint64(len(payload))))
					}
					length := wasmCall(ctx, st.m, "kw_virgl_reply_len", uint64(native))
					if length > 0 {
						p := wasmCall(ctx, st.m, "kw_virgl_reply_ptr", uint64(native))
						reply = bytes.Clone(heap(st.m, p, length))
						wasmCall(ctx, st.m, "kw_virgl_consume", uint64(native), length)
					}
					return nil
				})
				if e != nil || status < 0 {
					closeClient(id)
					reason := fmt.Sprintf("vtest status %d", status)
					if e != nil {
						reason = e.Error()
					}
					slog.Debug("virgl client failed", "client", id, "error", reason)
					if e = writeFrame(c, id, 3, []byte(reason)); e != nil {
						return e
					}
					break
				}
				if len(reply) != 0 {
					if e = writeFrame(c, id, 2, reply); e != nil {
						return e
					}
				}
				if status != 1 {
					break
				}
				select {
				case <-time.After(time.Millisecond):
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		case 5:
			slog.Debug("virgl guest bridge", "message", string(payload))
		case 3:
			closeClient(id)
		}
	}
}
