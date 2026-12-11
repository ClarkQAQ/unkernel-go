// SPDX-License-Identifier: MIT
// Guest ABI: pithings/unkernel js/core/block.ts.
package host

import (
	"context"
	"encoding/binary"
	"math"

	"github.com/tetratelabs/wazero/api"
	"unkernel/storage/disk"
)

type Block []disk.Device

func neg(errno int64) uint64 { return uint64(-errno) }

// view validates a guest's i64 address before converting to the wasm32 memory API.
func view(mem api.Memory, ptr, length uint64) ([]byte, bool) {
	if ptr > math.MaxUint32 || length > math.MaxUint32 || ptr+length > 1<<32 {
		return nil, false
	}
	return mem.Read(uint32(ptr), uint32(length))
}

func (disks Block) Call(_ context.Context, name string, mem api.Memory, args []uint64) (uint64, bool) {
	switch name {
	case "wasm_driver_block_info":
		if args[0] >= uint64(len(disks)) {
			return neg(19), true
		}
		d := disks[args[0]]
		info, ok := view(mem, args[1], 16)
		if !ok {
			return neg(14), true
		}
		var flags uint32 = 2 | 4 | 8
		if d.ReadOnly() {
			flags = 1
		}
		binary.LittleEndian.PutUint64(info, uint64(d.Size()))
		binary.LittleEndian.PutUint32(info[8:], flags)
		binary.LittleEndian.PutUint32(info[12:], 512)
		return 0, true
	case "wasm_driver_block_submit":
		return disks.submit(mem, args[0]), true
	case "wasm_driver_block_reap":
		return 0, true // All operations complete on the calling vCPU.
	default:
		return 0, false
	}
}

func (disks Block) submit(mem api.Memory, addr uint64) uint64 {
	req, ok := view(mem, addr, 32)
	if !ok {
		return neg(14)
	}
	le := binary.LittleEndian
	dev := le.Uint32(req)
	if uint64(dev) >= uint64(len(disks)) {
		return neg(19)
	}
	d := disks[dev]
	op, sector, size := le.Uint32(req[4:]), le.Uint64(req[8:]), le.Uint64(req[16:])
	if op == 2 {
		if d.Sync() != nil {
			return neg(5)
		}
		return 0
	}
	if sector > uint64(d.Size())/512 || size > uint64(d.Size())-sector*512 {
		return neg(5)
	}
	off := int64(sector * 512)
	if op != 0 && d.ReadOnly() {
		return neg(30)
	}
	switch op {
	case 3:
		if d.Discard(off, int64(size)) != nil {
			return neg(5)
		}
	case 4:
		if d.WriteZeroes(off, int64(size)) != nil {
			return neg(5)
		}
	case 0, 1:
		desc, ok := view(mem, addr+32, uint64(le.Uint32(req[24:]))*16)
		if !ok {
			return neg(14)
		}
		for len(desc) != 0 {
			ptr, n := le.Uint64(desc), le.Uint64(desc[8:])
			if n > size {
				return neg(5)
			}
			buf, ok := view(mem, ptr, n)
			if !ok {
				return neg(14)
			}
			var got int
			var err error
			if op == 0 {
				got, err = d.ReadAt(buf, off)
			} else {
				got, err = d.WriteAt(buf, off)
			}
			if err != nil || got != len(buf) {
				return neg(5)
			}
			size -= n
			off += int64(n)
			desc = desc[16:]
		}
		if size != 0 {
			return neg(5)
		}
	default:
		return neg(95)
	}
	return 0
}
