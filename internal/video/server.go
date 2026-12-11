package video

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	hw "github.com/shibukawa/hwmediacodec"
)

const maxFrame = 64 << 20

type Server struct {
	listener net.Listener
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	streams  map[net.Conn]struct{}
	wg       sync.WaitGroup
}

// Serve starts the kwva stream service on a guest-accessible listener.
func Serve(l net.Listener) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{listener: l, ctx: ctx, cancel: cancel, streams: map[net.Conn]struct{}{}}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			if ctx.Err() != nil {
				s.mu.Unlock()
				c.Close()
				return
			}
			s.streams[c] = struct{}{}
			s.wg.Add(1)
			s.mu.Unlock()
			go func() { defer s.wg.Done(); serveStream(ctx, c); s.mu.Lock(); delete(s.streams, c); s.mu.Unlock() }()
		}
	}()
	return s
}
func (s *Server) Close() error {
	s.cancel()
	err := s.listener.Close()
	s.mu.Lock()
	for c := range s.streams {
		c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

type msg struct {
	Op, Profile, Entry                               string
	R, Version, Width, Height, ID, Ctx, Pic, Surface int
	Surfaces                                         []int
	Bufs                                             [][3]int
}
type message map[string]any
type request struct {
	msg
	blob []byte
}

func readFrame(r io.Reader, m any) ([]byte, error) {
	var head [8]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, err
	}
	total := int(binary.LittleEndian.Uint32(head[:]))
	n := int(binary.LittleEndian.Uint32(head[4:]))
	off := (n + 3) &^ 3
	if total > maxFrame || n == 0 || off > total {
		return nil, errors.New("invalid kwva frame size")
	}
	data := make([]byte, total)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data[:n], m); err != nil {
		return nil, err
	}
	return data[off:], nil
}
func writeFrame(w io.Writer, m message, data []byte) error {
	j, err := json.Marshal(m)
	if err != nil {
		return err
	}
	off := (len(j) + 3) &^ 3
	if off+len(data) > maxFrame {
		return errors.New("kwva reply too large")
	}
	head := make([]byte, 8+off)
	binary.LittleEndian.PutUint32(head, uint32(off+len(data)))
	binary.LittleEndian.PutUint32(head[4:], uint32(len(j)))
	copy(head[8:], j)
	for _, b := range [][]byte{head, data} {
		for len(b) > 0 {
			n, err := w.Write(b)
			if err != nil {
				return err
			}
			if n == 0 {
				return io.ErrShortWrite
			}
			b = b[n:]
		}
	}
	return nil
}

type picture struct {
	id, surface, ctx int
	err              string
	done             bool
	waiting          time.Time
	requests         []int
	pixels           []byte
	width, height    int
}
type decoder struct {
	profile string
	hw.Decoder
	w, h    int
	pending int
	last    []byte
}
type stream struct {
	ctx        context.Context
	w          io.Writer
	err        error
	supported  bool
	maxW, maxH int
	contexts   map[int]*decoder
	pictures   map[int]*picture
	surfaces   map[int]int
}

func (s *stream) send(m message, data []byte) {
	if s.err == nil {
		s.err = writeFrame(s.w, m, data)
	}
}
func (s *stream) reply(r int, m message, data []byte) {
	if r == 0 {
		return
	}
	m["r"] = r
	s.send(m, data)
}
func (s *stream) fail(r int, err string) { s.reply(r, message{"err": err}, nil) }
func serveStream(parent context.Context, c net.Conn) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	defer c.Close()
	s := &stream{ctx: ctx, w: c, contexts: map[int]*decoder{}, pictures: map[int]*picture{}, surfaces: map[int]int{}, maxW: 4096, maxH: 4096}
	defer func() {
		for _, d := range s.contexts {
			d.Close()
		}
	}()
	in := make(chan request)
	go func() {
		defer close(in)
		for {
			var r request
			data, err := readFrame(c, &r.msg)
			if err != nil {
				return
			}
			r.blob = data
			select {
			case in <- r:
			case <-ctx.Done():
				return
			}
		}
	}()
	var tick *time.Ticker
	var pulse <-chan time.Time
	defer func() {
		if tick != nil {
			tick.Stop()
		}
	}()
	for s.err == nil {
		select {
		case <-ctx.Done():
			return
		case r, ok := <-in:
			if !ok {
				return
			}
			s.handle(r)
		case <-pulse:
			for id, d := range s.contexts {
				if d.pending > 0 {
					s.drain(id, d)
					for _, p := range s.pictures {
						if p.ctx == id && !p.done && !p.waiting.IsZero() && time.Since(p.waiting) > time.Second {
							s.flush(id, d)
							break
						}
					}
				}
			}
		}
		pending := false
		for _, d := range s.contexts {
			if d.pending > 0 {
				pending = true
				break
			}
		}
		if pending && tick == nil {
			tick = time.NewTicker(2 * time.Millisecond)
			pulse = tick.C
		} else if !pending && tick != nil {
			tick.Stop()
			tick = nil
			pulse = nil
		}
	}
}
func (s *stream) handle(r request) {
	switch r.Op {
	case "hello":
		if r.Version != 5 {
			s.fail(r.R, "kwva version 5 required")
			return
		}
		caps, _ := hw.Probe(s.ctx)
		for _, c := range caps {
			if c.Codec == hw.H264 && c.Direction == hw.Decode {
				s.supported = true
				if c.MaxWidth > 0 {
					s.maxW = min(c.MaxWidth, 4096)
				}
				if c.MaxHeight > 0 {
					s.maxH = min(c.MaxHeight, 4096)
				}
				break
			}
		}
		profiles := []string{}
		if vp9Available() {
			profiles = append(profiles, "vp9.0")
		}
		if s.supported {
			profiles = append(profiles, "h264.cb", "h264.main", "h264.high")
		}
		s.reply(r.R, message{"version": 5, "vendor": "unkernel-go", "profiles": profiles, "maxWidth": s.maxW, "maxHeight": s.maxH, "export": false, "put": false, "encode": message{}, "camera": false}, nil)
	case "ctx":
		if s.contexts[r.ID] != nil || !(s.supported && (r.Profile == "h264.cb" || r.Profile == "h264.main" || r.Profile == "h264.high") || vp9Available() && r.Profile == "vp9.0") || r.Entry == "enc" || r.Width <= 0 || r.Height <= 0 || r.Width > s.maxW || r.Height > s.maxH {
			s.fail(r.R, "unsupported video context")
			return
		}
		var codec hw.Decoder
		var err error
		if r.Profile == "vp9.0" {
			codec, err = newVP9(r.Width, r.Height)
		} else {
			codec, err = hw.NewDecoder(s.ctx, hw.H264, hw.WithOutputFormat(hw.NV12), hw.WithDecodeOrder())
		}
		if err != nil {
			s.fail(r.R, err.Error())
			return
		}
		s.contexts[r.ID] = &decoder{profile: r.Profile, Decoder: codec, w: r.Width, h: r.Height}
		s.reply(r.R, message{}, nil)
	case "dec":
		s.drop(r.Surface)
		p := &picture{id: r.Pic, surface: r.Surface, ctx: r.Ctx}
		s.pictures[p.id] = p
		s.surfaces[p.surface] = p.id
		d := s.contexts[p.ctx]
		if d == nil {
			s.finish(p, nil, "unknown decoder")
			return
		}
		d.pending++
		p.width, p.height = d.w, d.h
		var au []byte
		var key bool
		var err error
		if d.profile == "vp9.0" {
			au, key, err = vp9Unit(r.Bufs, r.blob)
		} else {
			au, key, err = accessUnit(d.profile, r.Bufs, r.blob, d.w, d.h)
		}
		if err == nil {
			packet := hw.Packet{Data: au, PTS: int64(p.id), DTS: int64(p.id), Keyframe: key}
			err = d.Send(s.ctx, packet)
			if errors.Is(err, hw.ErrAgain) {
				s.drain(p.ctx, d)
				err = d.Send(s.ctx, packet)
			}
		}
		if err != nil {
			s.finish(p, nil, err.Error())
			return
		}
		s.drain(p.ctx, d)
	case "wait", "get":
		p := s.pictures[r.Pic]
		if p == nil || r.Op == "get" && p.surface != r.Surface {
			s.fail(r.R, "unknown picture")
			return
		}
		if r.Op == "get" {
			if p.done {
				s.readback(p, r.R)
				return
			}
			p.requests = append(p.requests, r.R)
		}
		if !p.done && p.waiting.IsZero() {
			p.waiting = time.Now()
		}
	case "ctx_free":
		if d := s.contexts[r.ID]; d != nil {
			s.flush(r.ID, d)
			d.Close()
			delete(s.contexts, r.ID)
		}
	case "surf_free":
		for _, id := range r.Surfaces {
			s.drop(id)
		}
	default:
		s.fail(r.R, "unsupported kwva operation")
	}
}
func (s *stream) drop(surface int) {
	if id, ok := s.surfaces[surface]; ok {
		if p := s.pictures[id]; p != nil && !p.done {
			s.finish(p, nil, "surface freed")
		}
		delete(s.surfaces, surface)
		delete(s.pictures, id)
	}
}
func (s *stream) flush(id int, d *decoder) {
	err := d.Flush(s.ctx)
	s.drain(id, d)
	reason := "decoder returned no picture"
	if err != nil {
		reason = err.Error()
	}
	for _, p := range s.pictures {
		if p.ctx == id && !p.done {
			s.finish(p, nil, reason)
		}
	}
}
func (s *stream) drain(id int, d *decoder) {
	for {
		f, err := d.Receive(s.ctx)
		if err != nil {
			if !errors.Is(err, hw.ErrAgain) && !errors.Is(err, io.EOF) {
				for _, p := range s.pictures {
					if p.ctx == id && !p.done {
						s.finish(p, nil, err.Error())
					}
				}
			}
			return
		}
		p := s.pictures[int(f.PTS)]
		if p != nil && p.ctx == id && !p.done {
			pixels, err := nv12(f, p.width, p.height)
			if err != nil {
				s.finish(p, nil, err.Error())
			} else {
				d.last = pixels
				s.finish(p, pixels, "")
			}
		}
		f.Release()
	}
}
func nv12(f *hw.Frame, w, h int) ([]byte, error) {
	if f.Format != hw.NV12 || len(f.Planes) < 2 || len(f.Strides) < 2 || f.Width <= 0 || f.Height <= 0 {
		return nil, errors.New("invalid native NV12 frame")
	}
	pitch := (w + 63) &^ 63
	out := make([]byte, pitch*(h+(h+1)/2))
	for i := pitch * h; i < len(out); i++ {
		out[i] = 128
	}
	for plane := 0; plane < 2; plane++ {
		rows, cols, off := min(h, f.Height), min(w, f.Width), 0
		if plane == 1 {
			rows = (rows + 1) / 2
			cols = (cols + 1) &^ 1
			off = pitch * h
		}
		stride := f.Strides[plane]
		if stride < cols || (rows-1)*stride+cols > len(f.Planes[plane]) {
			return nil, fmt.Errorf("invalid NV12 plane %d", plane)
		}
		for y := 0; y < rows; y++ {
			copy(out[off+y*pitch:off+y*pitch+cols], f.Planes[plane][y*stride:y*stride+cols])
		}
	}
	return out, nil
}
func (s *stream) finish(p *picture, pixels []byte, reason string) {
	if p.done {
		return
	}
	p.done = true
	p.err = reason
	p.pixels = pixels
	event := message{"ev": "ready", "surface": p.surface, "pic": p.id}
	if d := s.contexts[p.ctx]; d != nil {
		d.pending--
		if reason != "" {
			p.pixels = d.last
		}
	}
	if reason != "" {
		event["ev"] = "error"
		event["err"] = reason
	}
	s.send(event, nil)
	for _, r := range p.requests {
		s.readback(p, r)
	}
	p.requests = nil
}
func (s *stream) readback(p *picture, r int) {
	if p.width <= 0 {
		s.fail(r, p.err)
		return
	}
	pitch := (p.width + 63) &^ 63
	m := message{"pic": p.id, "format": "NV12", "width": p.width, "height": p.height, "pitches": []int{pitch, pitch}, "offsets": []int{0, pitch * p.height}}
	if p.err != "" {
		m["failed"] = p.err
		if p.pixels == nil {
			p.pixels = make([]byte, pitch*(p.height+(p.height+1)/2))
			for i := range p.pixels {
				p.pixels[i] = 128
			}
		}
	}
	s.reply(r, m, p.pixels)
}
