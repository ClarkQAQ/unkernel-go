// Linux virtio-gpu DRM client: create a texture, submit a GPU clear, read it back.
package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"
	"unsafe"
)

func ioctl[T any](fd uintptr, op uintptr, arg *T) {
	_, _, err := syscall.Syscall(syscall.SYS_IOCTL, fd, 0xc0006440|unsafe.Sizeof(*arg)<<16|op, uintptr(unsafe.Pointer(arg)))
	if err != 0 {
		panic(fmt.Sprintf("virtio-gpu ioctl %d: %v", op, err))
	}
}
func checkVtest() {
	c, err := net.DialTimeout("unix", "/tmp/.virgl_test", 3*time.Second)
	if err != nil {
		panic(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	var req []byte
	put := func(v uint32) { req = binary.LittleEndian.AppendUint32(req, v) }
	put(6)
	put(8)
	req = append(req, []byte("probe\x00")...)
	put(0)
	put(9)
	if _, err = c.Write(req); err != nil {
		panic(err)
	}
	var header [8]byte
	if _, err = io.ReadFull(c, header[:]); err != nil {
		panic(err)
	}
	size := binary.LittleEndian.Uint32(header[:])
	if binary.LittleEndian.Uint32(header[4:]) != 2 || size != 1409 {
		panic(fmt.Sprintf("unexpected vtest GET_CAPS2 reply %x", header))
	}
	caps := make([]byte, size-1)
	if _, err = io.ReadFull(c, caps); err != nil {
		panic(err)
	}
	if binary.LittleEndian.Uint32(caps[66*4:]) < 130 {
		panic("vtest reports no GLSL")
	}
}
func main() {
	checkVtest()
	f, e := os.OpenFile("/dev/dri/renderD128", os.O_RDWR, 0)
	if e != nil {
		panic(e)
	}
	defer f.Close()
	fd := f.Fd()
	var features uint64
	param := struct {
		Param uint64
		Value *uint64
	}{1, &features}
	ioctl(fd, 3, &param)
	if features == 0 {
		panic("virgl unavailable")
	}
	caps := make([]byte, 1408)
	capReq := struct {
		ID, Version uint32
		Addr        *byte
		Size, Pad   uint32
	}{2, 2, &caps[0], uint32(len(caps)), 0}
	ioctl(fd, 9, &capReq)
	if binary.LittleEndian.Uint32(caps[66*4:]) == 0 {
		panic("virgl reported no GLSL")
	}
	res := struct{ Target, Format, Bind, Width, Height, Depth, ArraySize, LastLevel, Samples, Flags, BO, Resource, Size, Stride uint32 }{Target: 2, Format: 1, Bind: 10, Width: 4, Height: 4, Depth: 1, ArraySize: 1, Size: 4096, Stride: 16}
	ioctl(fd, 4, &res)
	mapping := struct {
		Offset      uint64
		Handle, Pad uint32
	}{Handle: res.BO}
	ioctl(fd, 1, &mapping)
	pixels, e := syscall.Mmap(int(fd), int64(mapping.Offset), 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if e != nil {
		panic(e)
	}
	// CREATE_OBJECT(surface), SET_FRAMEBUFFER_STATE, CLEAR(color0; RGBA red).
	words := []uint32{5<<16 | 8<<8 | 1, 1, res.Resource, 1, 0, 0, 3<<16 | 5, 1, 0, 1, 8<<16 | 7, 4, 0x3f800000, 0, 0, 0x3f800000, 0, 0, 0}
	exec := struct {
		Flags, Size             uint32
		Cmd, BOs                *uint32
		NBO                     uint32
		Fence                   int32
		Ring, Stride, NIn, NOut uint32
		In, Out                 uint64
	}{Size: uint32(4 * len(words)), Cmd: &words[0], BOs: &res.BO, NBO: 1}
	ioctl(fd, 2, &exec)
	tx := struct{ BO, X, Y, Z, W, H, D, Level, Offset, Stride, Layer uint32 }{BO: res.BO, W: 4, H: 4, D: 1}
	ioctl(fd, 6, &tx)
	wait := struct{ BO, Flags uint32 }{res.BO, 0}
	ioctl(fd, 8, &wait)
	for i := 0; i < 64; i += 4 {
		if binary.LittleEndian.Uint32(pixels[i:]) != 0xffff0000 {
			panic(fmt.Sprintf("GPU clear pixel %d: %x", i/4, pixels[i:i+4]))
		}
	}
	fmt.Println("virgl DRM clear verified")
}
