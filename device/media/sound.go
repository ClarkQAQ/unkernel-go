package media

import (
	"context"
	"encoding/binary"
	audio "github.com/ciranda-dev/kolo-audio"
	"sync"
	"sync/atomic"
	"time"
)

type soundFormat struct{ rate, channels, bytes int }

func (d *Devices) audioEvent(i int, a []uint64) {
	if i == 0 && !d.cfg.Playback || i == 1 && !d.cfg.Microphone {
		return
	}
	event := uint32(a[0])
	if event <= 4 {
		d.open[i] = event != 0
	}
	s := d.sound[i]
	switch event {
	case 0, 1, 2, 4:
		if s != nil {
			if i == 0 && event == 4 && a[1] == 1 {
				s.drain.Store(true)
				s.signal()
			} else {
				s.cancel()
			}
			d.sound[i] = nil
		}
		if event == 0 || event == 1 {
			d.formats[i] = soundFormat{}
		}
		if event == 2 {
			d.formats[i] = soundFormat{}
			rate, ch, sample := int(a[1]), int(a[2]), int(a[3])
			if rate >= 8000 && rate <= 48000 && ch >= 1 && ch <= 2 && (sample == 1 || sample == 2) {
				d.formats[i] = soundFormat{rate, ch, sample}
			}
		}
	case 3:
		if s != nil || d.formats[i].rate == 0 {
			return
		}
		ctx, cancel := context.WithCancel(d.ctx)
		f := d.formats[i]
		s = &soundStream{soundFormat: f, cancel: cancel, buf: make([]int16, (f.rate/4)*f.channels), wake: make(chan struct{}, 1)}
		d.sound[i] = s
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			var err error
			if i == 0 {
				err = s.play(ctx, d.cfg.OutputID)
			} else {
				err = s.capture(ctx, d.cfg.InputID)
			}
			if err != nil && ctx.Err() == nil {
				d.report("audio", err)
			}
			cancel()
		}()
	}
}

type soundStream struct {
	soundFormat
	cancel         context.CancelFunc
	mu             sync.Mutex
	buf            []int16
	head, n        int
	wake           chan struct{}
	hardwareFrames atomic.Int64
	drain          atomic.Bool
}

func (s *soundStream) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// push keeps complete interleaved frames and bounds latency if the host stalls.
func (s *soundStream) push(in []int16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(in) >= len(s.buf) {
		in = in[len(in)-len(s.buf):]
		s.head = 0
		s.n = 0
	}
	if extra := s.n + len(in) - len(s.buf); extra > 0 {
		s.head = (s.head + extra) % len(s.buf)
		s.n -= extra
	}
	tail := (s.head + s.n) % len(s.buf)
	n := copy(s.buf[tail:], in)
	copy(s.buf, in[n:])
	s.n += len(in)
	s.signal()
}
func (s *soundStream) pop(out []int16) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := min(s.n, len(out))
	n := copy(out[:k], s.buf[s.head:])
	copy(out[n:k], s.buf[:k-n])
	s.head = (s.head + k) % len(s.buf)
	s.n -= k
	return k
}
func (s *soundStream) queued() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n/s.channels + int(s.hardwareFrames.Load())
}
func (s *soundStream) write(b []byte) int {
	n := len(b) / (s.bytes * s.channels) * s.channels
	if n == 0 {
		return s.queued()
	}
	p := make([]int16, n)
	for i := range p {
		if s.bytes == 1 {
			p[i] = (int16(b[i]) - 128) << 8
		} else {
			p[i] = int16(binary.LittleEndian.Uint16(b[i*2:]))
		}
	}
	s.push(p)
	return s.queued()
}
func (s *soundStream) read(b []byte) int {
	n := len(b) / (s.bytes * s.channels) * s.channels
	if n == 0 {
		return 0
	}
	p := make([]int16, n)
	n = s.pop(p)
	for i, v := range p[:n] {
		if s.bytes == 1 {
			b[i] = byte((int32(v) >> 8) + 128)
		} else {
			binary.LittleEndian.PutUint16(b[i*2:], uint16(v))
		}
	}
	return n * s.bytes
}
func (s *soundStream) config(id string) audio.Config {
	return audio.Config{DeviceID: id, Format: audio.Format{SampleRate: s.rate, Channels: s.channels}}
}
func (s *soundStream) play(ctx context.Context, id string) error {
	o, e := audio.OpenOutput(s.config(id))
	if e != nil {
		return e
	}
	defer o.Close()
	b := make([]int16, max(1, s.rate/100)*s.channels)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.hardwareFrames.Store(int64(o.Stats().Buffered))
		n := s.pop(b)
		if n > 0 {
			if _, e = o.Write(ctx, b[:n]); e != nil {
				return e
			}
			continue
		}
		if s.drain.Load() {
			if o.Stats().Buffered == 0 {
				return nil
			}
			select {
			case <-time.After(5 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		select {
		case <-s.wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
func (s *soundStream) capture(ctx context.Context, id string) error {
	if e := audio.RequestAccess(ctx); e != nil {
		return e
	}
	in, e := audio.OpenInput(s.config(id))
	if e != nil {
		return e
	}
	defer in.Close()
	b := make([]int16, max(1, s.rate/100)*s.channels)
	for {
		n, e := in.Read(ctx, b)
		if e != nil {
			return e
		}
		if n > 0 {
			s.push(b[:n])
		}
	}
}
