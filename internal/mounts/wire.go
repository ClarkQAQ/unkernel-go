package mounts

import (
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"syscall"
)

const maxSize = 128 << 10

var le = binary.LittleEndian

type wireError uint32

func (e wireError) Error() string { return "9P file operation failed" }

// Unwind one request. The connection continues after sending its Rlerror reply.
func fail(err error) {
	if err != nil {
		panic(fileError{err})
	}
}

type fileError struct{ err error }

func errno(err error) uint32 {
	var e wireError
	if errors.As(err, &e) {
		return uint32(e)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return 2
	case errors.Is(err, fs.ErrPermission):
		return 13
	case errors.Is(err, fs.ErrExist):
		return 17
	case errors.Is(err, fs.ErrInvalid):
		return 22
	case errors.Is(err, syscall.ENOTDIR):
		return 20
	case errors.Is(err, syscall.EISDIR):
		return 21
	case errors.Is(err, syscall.ENOTEMPTY):
		return 39
	case errors.Is(err, syscall.ENOSPC):
		return 28
	default:
		return 5
	}
}

type reader struct{ data []byte }

func (r *reader) take(n int) []byte {
	if n < 0 || n > len(r.data) {
		fail(wireError(71))
	}
	p := r.data[:n]
	r.data = r.data[n:]
	return p
}
func (r *reader) u8() byte    { return r.take(1)[0] }
func (r *reader) u16() uint16 { return le.Uint16(r.take(2)) }
func (r *reader) u32() uint32 { return le.Uint32(r.take(4)) }
func (r *reader) u64() uint64 { return le.Uint64(r.take(8)) }
func (r *reader) str() string { return string(r.take(int(r.u16()))) }

type writer []byte

func (w *writer) u8(a byte)    { *w = append(*w, a) }
func (w *writer) u16(a uint16) { *w = le.AppendUint16(*w, a) }
func (w *writer) u32(a uint32) { *w = le.AppendUint32(*w, a) }
func (w *writer) u64(a uint64) { *w = le.AppendUint64(*w, a) }
func (w *writer) str(s string) { w.u16(uint16(len(s))); *w = append(*w, s...) }
func (s *session) run(conn io.ReadWriter) {
	defer func() { s.mu.Lock(); defer s.mu.Unlock(); s.clear() }()
	for {
		var h [7]byte
		if _, err := io.ReadFull(conn, h[:1]); err != nil {
			return
		}
		s.mu.Lock()
		err := s.message(conn, h)
		s.mu.Unlock()
		if err != nil {
			return
		}
	}
}
func (s *session) message(conn io.ReadWriter, h [7]byte) error {
	if _, err := io.ReadFull(conn, h[1:]); err != nil {
		return err
	}
	n := le.Uint32(h[:])
	if n < 7 || n > s.msize {
		return wireError(71)
	}
	b := make([]byte, n-7)
	if _, err := io.ReadFull(conn, b); err != nil {
		return err
	}
	_, err := conn.Write(s.reply(h[4], le.Uint16(h[5:]), b))
	return err
}
func (s *session) reply(op byte, tag uint16, in []byte) (out []byte) {
	defer func() {
		if v := recover(); v != nil {
			e, ok := v.(fileError)
			if !ok {
				panic(v)
			}
			out = make([]byte, 11)
			le.PutUint32(out, 11)
			out[4] = 7
			le.PutUint16(out[5:], tag)
			le.PutUint32(out[7:], errno(e.err))
		}
	}()
	w := writer(make([]byte, 7))
	s.handle(op, &reader{in}, &w)
	le.PutUint32(w, uint32(len(w)))
	w[4] = op + 1
	le.PutUint16(w[5:], tag)
	return w
}
