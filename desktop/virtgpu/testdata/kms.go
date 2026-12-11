// Alpine-side DRM KMS client. All structures use the Linux arm64 UAPI layout.
package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

type mode struct {
	Clock                                                                                        uint32
	HDisplay, HSyncStart, HSyncEnd, HTotal, HSkew, VDisplay, VSyncStart, VSyncEnd, VTotal, VScan uint16
	Refresh, Flags, Type                                                                         uint32
	Name                                                                                         [32]byte
}

func ioctl[T any](fd uintptr, op uintptr, arg *T) {
	_, _, err := syscall.Syscall(syscall.SYS_IOCTL, fd, 0xc0006400|unsafe.Sizeof(*arg)<<16|op, uintptr(unsafe.Pointer(arg)))
	if err != 0 {
		panic(fmt.Sprintf("DRM ioctl %#x: %v", op, err))
	}
}
func main() {
	render, err := os.OpenFile("/dev/dri/renderD128", os.O_RDWR, 0)
	if err != nil {
		panic(err)
	}
	render.Close()
	f, err := os.OpenFile("/dev/dri/card0", os.O_RDWR, 0)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	fd := f.Fd()
	res := struct {
		FB, CRTC, Connector, Encoder                             *uint32
		NFB, NCRTC, NConnector, NEncoder, MinW, MaxW, MinH, MaxH uint32
	}{}
	ioctl(fd, 0xa0, &res)
	if res.NCRTC != 1 || res.NConnector != 1 {
		panic("expected one CRTC and connector")
	}
	var cid, crtcID uint32
	res.CRTC, res.Connector = &crtcID, &cid
	res.NFB, res.NEncoder = 0, 0
	ioctl(fd, 0xa0, &res)
	conn := struct {
		Encoders                                                                                           *uint32
		Modes                                                                                              *mode
		Props                                                                                              *uint32
		Values                                                                                             *uint64
		NModes, NProps, NEncoders, Encoder, ID, Type, TypeID, Connection, MMWidth, MMHeight, Subpixel, Pad uint32
	}{ID: cid}
	ioctl(fd, 0xa7, &conn)
	if conn.NModes == 0 || conn.Connection != 1 {
		panic("missing KMS mode")
	}
	modes := make([]mode, conn.NModes)
	conn.Modes = &modes[0]
	conn.NProps, conn.NEncoders = 0, 0
	ioctl(fd, 0xa7, &conn)
	w, h := uint32(modes[0].HDisplay), uint32(modes[0].VDisplay)
	dumb := struct {
		Height, Width, Bpp, Flags, Handle, Pitch uint32
		Size                                     uint64
	}{Height: h, Width: w, Bpp: 32}
	ioctl(fd, 0xb2, &dumb)
	mapping := struct {
		Handle, Pad uint32
		Offset      uint64
	}{Handle: dumb.Handle}
	ioctl(fd, 0xb3, &mapping)
	pixels, err := syscall.Mmap(int(fd), int64(mapping.Offset), int(dumb.Size), syscall.PROT_WRITE|syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		panic(err)
	}
	fb := struct{ ID, Width, Height, Pitch, Bpp, Depth, Handle uint32 }{Width: w, Height: h, Pitch: dumb.Pitch, Bpp: 32, Depth: 24, Handle: dumb.Handle}
	for y := range h {
		for x := range w {
			binary.LittleEndian.PutUint32(pixels[y*dumb.Pitch+x*4:], 0x123456)
		}
	}
	ioctl(fd, 0xae, &fb)
	crtc := struct {
		Connectors                        *uint32
		Count, ID, FB, X, Y, Gamma, Valid uint32
		Mode                              mode
	}{Connectors: &cid, Count: 1, ID: crtcID, FB: fb.ID, Valid: 1, Mode: modes[0]}
	ioctl(fd, 0xa2, &crtc)
	clip := [4]uint16{10, 12, 18, 22}
	for y := clip[1]; y < clip[3]; y++ {
		for x := clip[0]; x < clip[2]; x++ {
			binary.LittleEndian.PutUint32(pixels[uint32(y)*dumb.Pitch+uint32(x)*4:], 0x876543)
		}
	}
	dirty := struct {
		FB, Flags, Color, Count uint32
		Clips                   *[4]uint16
	}{FB: fb.ID, Count: 1, Clips: &clip}
	ioctl(fd, 0xb1, &dirty)
	fmt.Printf("DRM ready %dx%d\n", w, h)
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat("/fixture/release"); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	panic("KMS frame not observed")
}
