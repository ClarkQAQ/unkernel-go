package disk

import (
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type template struct {
	size, block int64
	indices     []int64
	input       *bufio.Reader
}

func parseTemplate(src io.Reader) (template, error) {
	var t template
	if src == nil {
		return t, errors.New("missing KWSPARS1 template")
	}
	r := bufio.NewReader(src)
	magic, err := r.Peek(2)
	if err != nil {
		return t, err
	}
	if magic[0] == 31 && magic[1] == 139 {
		gz, e := gzip.NewReader(r)
		if e != nil {
			return t, e
		}
		r = bufio.NewReader(gz)
	}
	var h [24]byte
	if _, err = io.ReadFull(r, h[:]); err != nil {
		return t, err
	}
	t.size = int64(binary.LittleEndian.Uint64(h[8:]))
	t.block = int64(binary.LittleEndian.Uint32(h[16:]))
	count := int64(binary.LittleEndian.Uint32(h[20:]))
	if string(h[:8]) != "KWSPARS1" || t.size < 0 || t.size%512 != 0 || t.block < 512 || t.block&(t.block-1) != 0 || count > t.size/t.block {
		return t, errors.New("invalid KWSPARS1 geometry")
	}
	var prev int64 = -1
	for i := int64(0); i < count; i++ {
		var b [8]byte
		if _, err = io.ReadFull(r, b[:]); err != nil {
			return t, err
		}
		idx := int64(binary.LittleEndian.Uint64(b[:]))
		if idx <= prev || idx >= t.size/t.block {
			return t, fmt.Errorf("invalid KWSPARS1 block index %d", idx)
		}
		t.indices = append(t.indices, idx)
		prev = idx
	}
	t.input = r
	return t, nil
}
func (t template) apply(dst io.WriterAt) error {
	var buf [64 * 1024]byte
	for _, index := range t.indices {
		for off := int64(0); off < t.block; {
			k := min(t.block-off, int64(len(buf)))
			if _, e := io.ReadFull(t.input, buf[:k]); e != nil {
				return e
			}
			if _, e := dst.WriteAt(buf[:k], index*t.block+off); e != nil {
				return e
			}
			off += k
		}
	}
	if _, e := t.input.ReadByte(); e == nil {
		return errors.New("trailing KWSPARS1 data")
	} else if e != io.EOF {
		return e
	}
	return nil
}

// CreateFile creates a new sparse raw disk from a KWSPARS1 template.
func CreateFile(path string, src io.Reader) (d Device, err error) {
	t, e := parseTemplate(src)
	if e != nil {
		return nil, e
	}
	lock, e := lockWriter(path, true)
	if e != nil {
		return nil, e
	}
	defer func() {
		if err != nil {
			lock.Close()
		}
	}()
	// Publish a fully written disk without replacing an existing image.
	f, e := os.CreateTemp(filepath.Dir(path), ".unkernel-disk-*")
	if e != nil {
		return nil, e
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if e = prepareSparse(f); e != nil {
		return nil, e
	}
	if e = f.Truncate(t.size); e != nil {
		return nil, e
	}
	if e = t.apply(f); e != nil {
		return nil, e
	}
	if e = f.Sync(); e != nil {
		return nil, e
	}
	if e = f.Close(); e != nil {
		return nil, e
	}
	if e = os.Link(f.Name(), path); e != nil {
		return nil, e
	}
	if e = os.Remove(f.Name()); e != nil {
		return nil, e
	}
	if e = syncDir(filepath.Dir(path)); e != nil {
		return nil, e
	}
	return openFile(path, false, lock)
}
