package kernel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"unkernel/storage/snapshot"
)

type snapshotRequest struct {
	ctx    context.Context
	save   func(*snapshot.Image) error
	result chan error
}
type snapshotSlot struct {
	sync.Mutex
	req *snapshotRequest
}

func (k *VM) Snapshot(ctx context.Context, save func(*snapshot.Image) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if k.mod.ExportedFunction("kw_resume") == nil {
		return errors.New("this kernel cannot resume a snapshot")
	}
	r := &snapshotRequest{ctx: ctx, save: save, result: make(chan error, 1)}
	k.snap.Lock()
	if k.snap.req != nil {
		k.snap.Unlock()
		return errors.New("snapshot already in progress")
	}
	k.snap.req = r
	k.snap.Unlock()
	k.IRQ(8)
	select {
	case err := <-r.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-k.done:
		return errors.New("kernel stopped before snapshot")
	}
}
func (k *VM) fingerprint() string {
	g := k.mod.ExportedGlobal("linux_banner")
	if g == nil {
		return ""
	}
	b, ok := k.mem.Read(uint32(g.Get()), 512)
	if !ok {
		return ""
	}
	b, _, _ = bytes.Cut(b, []byte{0})
	return strings.TrimSpace(string(b))
}
func (k *VM) snapshotPoint(a []uint64) uint64 {
	k.snap.Lock()
	r := k.snap.req
	k.snap.Unlock()
	if r == nil {
		return neg(16)
	}
	defer func() {
		k.snap.Lock()
		if k.snap.req == r {
			k.snap.req = nil
		}
		k.snap.Unlock()
	}()
	if err := r.ctx.Err(); err != nil {
		r.result <- err
		return neg(16)
	}
	if errno := int32(a[0]); errno != 0 {
		r.result <- fmt.Errorf("guest snapshot failed with status %d", errno)
		return 0
	}
	k.inputMu.Lock()
	input := bytes.Clone(k.input.Bytes())
	k.inputMu.Unlock()
	h := snapshot.Header{Version: 1, Fingerprint: k.fingerprint(), CPUs: k.cfg.CPUs, MemoryBytes: uint64(k.mem.Size()), MonotonicMS: float64(k.clock(1)) / 1e6, ConsoleSize: k.consoleSize.Load()}
	image := &snapshot.Image{Header: h, Input: input}
	var free []byte
	var bits uint64
	if len(a) >= 4 && a[3] != 0 {
		bits = min(a[3], h.MemoryBytes/4096)
		free, _ = k.mem.Read(uint32(a[2]), uint32((bits+7)/8))
		if free == nil {
			bits = 0
		}
	}
	var zero [snapshot.PageSize]byte
	var scratch [snapshot.PageSize]byte
	for off := uint64(0); off < h.MemoryBytes; off += snapshot.PageSize {
		b, _ := k.mem.Read(uint32(off), snapshot.PageSize)
		for p := 0; p < snapshot.PageSize/4096; p++ {
			i := off/4096 + uint64(p)
			dst := scratch[p*4096 : (p+1)*4096]
			if i < bits && free[i/8]&(1<<(i%8)) != 0 {
				clear(dst)
				image.FreeBytes += 4096
			} else {
				copy(dst, b[p*4096:(p+1)*4096])
			}
		}
		if !bytes.Equal(scratch[:], zero[:]) {
			image.Pages = append(image.Pages, snapshot.Page{Index: uint32(off / snapshot.PageSize), Data: bytes.Clone(scratch[:])})
		}
	}
	err := r.save(image)
	r.result <- err
	if err != nil {
		return neg(16)
	}
	return 0
}
func (k *VM) loadSnapshot(s *snapshot.Image) error {
	if s.Fingerprint != k.fingerprint() || uint64(k.mem.Size()) != s.MemoryBytes || s.CPUs != k.cfg.CPUs {
		return errors.New("snapshot kernel fingerprint, memory size, or CPU count mismatch")
	}
	end := k.mod.ExportedGlobal("_end")
	if end == nil {
		return errors.New("missing kernel _end")
	}
	b, ok := k.mem.Read(0, uint32(end.Get()))
	if !ok {
		return errors.New("invalid kernel image bounds")
	}
	clear(b)
	for _, p := range s.Pages {
		if len(p.Data) != snapshot.PageSize || uint64(p.Index)*snapshot.PageSize >= s.MemoryBytes {
			return errors.New("snapshot page is outside guest memory")
		}
		k.mem.Write(p.Index*snapshot.PageSize, p.Data)
	}
	k.mem.WriteUint32Le(k.irqAddr, 0)
	k.consoleSize.Store(s.ConsoleSize)
	k.input.Write(s.Input)
	k.start = time.Now().Add(-time.Duration(s.MonotonicMS * 1e6))
	return nil
}
