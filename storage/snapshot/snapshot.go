// Package snapshot reads and writes unkernel's KWSNAP1 machine image.
package snapshot

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
)

const PageSize = 65536
const magic = "KWSNAP1\n"

type Disk struct {
	Name     string `json:"name"`
	Identity string `json:"identity"`
	Gen      uint64 `json:"gen"`
	Stamp    string `json:"stamp,omitempty"`
}

type Header struct {
	Version     int                        `json:"version"`
	Fingerprint string                     `json:"fingerprint"`
	CPUs        int                        `json:"cpus"`
	Memory64    bool                       `json:"memory64"`
	MemoryBytes uint64                     `json:"memoryBytes"`
	FreeBytes   uint64                     `json:"freeBytes"`
	MonotonicMS float64                    `json:"monotonicMs"`
	ConsoleSize uint32                     `json:"consoleSize"`
	InputBytes  int                        `json:"inputBytes"`
	Chunks      int                        `json:"chunks"`
	Disks       []Disk                     `json:"disks"`
	Devices     map[string]json.RawMessage `json:"devices"`
	TTYs        json.RawMessage            `json:"ttys,omitempty"`
}

// Image owns compact copies of populated 64 KiB pages.
type Image struct {
	Header
	Input []byte
	Pages []Page
}
type Page struct {
	Index uint32
	Data  []byte
}

func validate(h Header) error {
	if h.Version != 1 || h.Memory64 || h.MemoryBytes == 0 || h.MemoryBytes > 1<<32 || h.MemoryBytes%PageSize != 0 {
		return errors.New("unsupported snapshot version or memory layout")
	}
	if h.CPUs < 0 || h.CPUs > 16 || h.InputBytes < 0 || h.Chunks < 0 || uint64(h.Chunks) > h.MemoryBytes/PageSize || h.FreeBytes > h.MemoryBytes {
		return errors.New("invalid snapshot counts")
	}
	return nil
}

func (s *Image) Encode(w io.Writer) error {
	h := s.Header
	h.InputBytes = len(s.Input)
	h.Chunks = len(s.Pages)
	if err := validate(h); err != nil {
		return err
	}
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	if len(b) > math.MaxUint32 {
		return errors.New("snapshot header too large")
	}
	var prefix [12]byte
	copy(prefix[:], magic)
	binary.LittleEndian.PutUint32(prefix[8:], uint32(len(b)))
	write := func(p []byte) error {
		n, e := w.Write(p)
		if e == nil && n != len(p) {
			return io.ErrShortWrite
		}
		return e
	}
	for _, p := range [][]byte{prefix[:], b, s.Input} {
		if err := write(p); err != nil {
			return err
		}
	}
	var idx [4]byte
	seen := make(map[uint32]bool, len(s.Pages))
	for _, p := range s.Pages {
		if len(p.Data) != PageSize || uint64(p.Index) >= h.MemoryBytes/PageSize || seen[p.Index] {
			return errors.New("invalid snapshot memory page")
		}
		seen[p.Index] = true
		binary.LittleEndian.PutUint32(idx[:], p.Index)
		if err := write(idx[:]); err != nil {
			return err
		}
		if err := write(p.Data); err != nil {
			return err
		}
	}
	return nil
}

func Decode(data []byte) (*Image, error) {
	if len(data) < 12 || string(data[:8]) != magic {
		return nil, errors.New("not an unkernel snapshot")
	}
	n := binary.LittleEndian.Uint32(data[8:])
	data = data[12:]
	if uint64(n) > uint64(len(data)) {
		return nil, io.ErrUnexpectedEOF
	}
	s := new(Image)
	if err := json.Unmarshal(data[:n], &s.Header); err != nil {
		return nil, err
	}
	if err := validate(s.Header); err != nil {
		return nil, err
	}
	if s.CPUs == 0 {
		s.CPUs = 1
	}
	data = data[n:]
	if s.InputBytes > len(data) || uint64(len(data)-s.InputBytes) != uint64(s.Chunks)*(PageSize+4) {
		return nil, errors.New("incorrect snapshot payload length")
	}
	s.Input = bytes.Clone(data[:s.InputBytes])
	data = data[s.InputBytes:]
	seen := make(map[uint32]bool, s.Chunks)
	for len(data) > 0 {
		i := binary.LittleEndian.Uint32(data)
		if uint64(i) >= s.MemoryBytes/PageSize || seen[i] {
			return nil, fmt.Errorf("invalid snapshot page %d", i)
		}
		seen[i] = true
		s.Pages = append(s.Pages, Page{i, bytes.Clone(data[4 : 4+PageSize])})
		data = data[4+PageSize:]
	}
	return s, nil
}
