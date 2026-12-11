// Guest-side usbfs bulk loopback for TestAlpineUSB.
package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

var absent = errors.New("missing USB 1209:0001")

func attempt() error {
	paths, e := filepath.Glob("/dev/bus/usb/*/*")
	if e != nil {
		return e
	}
	for _, p := range paths {
		f, e := os.OpenFile(p, os.O_RDWR, 0)
		if e != nil {
			continue
		}
		var desc [18]byte
		_, e = f.Read(desc[:])
		if e != nil || binary.LittleEndian.Uint16(desc[8:]) != 0x1209 || binary.LittleEndian.Uint16(desc[10:]) != 1 {
			f.Close()
			continue
		}
		defer f.Close()
		var iface uint32
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), 0x8004550f, uintptr(unsafe.Pointer(&iface)))
		if errno != 0 {
			return errno
		}
		data := []byte("Alpine USB bulk loopback")
		got := make([]byte, len(data))
		for i, p := range [][]byte{data, got} {
			ep := uint32(1)
			if i == 1 {
				ep |= 0x80
			}
			req := struct {
				Endpoint, Len, Timeout, Pad uint32
				Data                        *byte
			}{ep, uint32(len(p)), 2000, 0, &p[0]}
			n, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), 0xc0185502, uintptr(unsafe.Pointer(&req)))
			if e != 0 {
				return e
			}
			if n != uintptr(len(p)) {
				return fmt.Errorf("short bulk %d", n)
			}
		}
		if !bytes.Equal(data, got) {
			return fmt.Errorf("echo %q", got)
		}
		fmt.Println(string(got))
		return nil
	}
	return absent
}
func main() {
	deadline := time.Now().Add(5 * time.Second)
	for {
		e := attempt()
		if e == nil {
			return
		}
		if errors.Is(e, absent) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
