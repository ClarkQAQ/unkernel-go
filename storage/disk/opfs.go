package disk

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const slotSize = 4096

type directoryHeader struct {
	Version  uint32 `json:"v"`
	Seq      uint64 `json:"seq"`
	Identity string `json:"identity"`
	Size     int64  `json:"size"`
	Extent   int64  `json:"extent"`
	UID      string `json:"uid"`
	Gen      uint64 `json:"gen"`
	Complete bool   `json:"complete"`
	Origin   string `json:"origin,omitempty"`
	From     string `json:"from,omitempty"`
	Created  int64  `json:"created,omitempty"`
	Updated  int64  `json:"updated,omitempty"`
}

func readDirectoryHeader(data []byte) (directoryHeader, error) {
	var best directoryHeader
	for pos := 0; pos < 2*slotSize && pos+16 <= len(data); pos += slotSize {
		b := data[pos:min(pos+slotSize, len(data))]
		n := binary.LittleEndian.Uint32(b[8:])
		if string(b[:8]) != "KWOPFSH1" || uint64(n) > uint64(len(b)-16) {
			continue
		}
		payload := b[16 : 16+n]
		if crc32.ChecksumIEEE(payload) != binary.LittleEndian.Uint32(b[12:]) {
			continue
		}
		var h directoryHeader
		if json.Unmarshal(payload, &h) != nil || h.Version != 1 || h.Extent <= 0 || h.Extent%4096 != 0 || h.Size < 0 || h.Size%512 != 0 || h.UID == "" || h.Identity == "" {
			continue
		}
		if h.Seq > best.Seq {
			best = h
		}
	}
	if !best.Complete {
		return best, errors.New("missing complete KWOPFSH1 disk header")
	}
	return best, nil
}
func (h directoryHeader) write(path string) (directoryHeader, error) {
	next := h
	next.Seq++
	next.Updated = time.Now().UnixMilli()
	b, e := json.Marshal(next)
	if e != nil {
		return h, e
	}
	if len(b) > slotSize-16 {
		return h, errors.New("directory header too large")
	}
	var slot [slotSize]byte
	copy(slot[:], "KWOPFSH1")
	binary.LittleEndian.PutUint32(slot[8:], uint32(len(b)))
	binary.LittleEndian.PutUint32(slot[12:], crc32.ChecksumIEEE(b))
	copy(slot[16:], b)
	f, e := os.OpenFile(filepath.Join(path, "meta"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return h, e
	}
	_, e = f.WriteAt(slot[:], int64(next.Seq&1)*slotSize)
	if e == nil {
		e = f.Sync()
	}
	e = errors.Join(e, f.Close())
	if e != nil {
		return h, e
	}
	return next, nil
}
func newDirectoryHeader(n int64) directoryHeader {
	return directoryHeader{Version: 1, Size: n, Extent: extentSize, Identity: fmt.Sprintf("kwdata-v1 size=%d bs=4096", n), UID: rand.Text(), Complete: true, Origin: "template", Created: time.Now().UnixMilli()}
}
func (d *directory) markWrite() error {
	if d.header == nil {
		return d.gen.write()
	}
	if d.gen.dirty {
		return nil
	}
	h := *d.header
	h.Gen++
	h, e := h.write(d.path)
	if e != nil {
		return e
	}
	d.header = &h
	d.gen.dirty = true
	return nil
}
func (d *directory) opfsState() State {
	h := d.header
	id, _, _ := strings.Cut(h.Identity, " size=")
	name := "kwdisk:" + id
	return State{Name: name, Identity: fmt.Sprintf("store %s %s uid=%s", name, h.Identity, h.UID), Gen: h.Gen}
}
