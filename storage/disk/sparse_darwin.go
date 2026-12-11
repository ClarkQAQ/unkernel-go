package disk

import (
	"golang.org/x/sys/unix"
	"os"
	"unsafe"
)

func prepareSparse(*os.File) error { return nil }
func punch(f *os.File, off, n int64) error {
	arg := struct {
		Flags, Reserved uint32
		Offset, Length  int64
	}{Offset: off, Length: n}
	_, _, errno := unix.Syscall(unix.SYS_FCNTL, f.Fd(), unix.F_PUNCHHOLE, uintptr(unsafe.Pointer(&arg)))
	if errno != 0 {
		return errno
	}
	return nil
}
func syncDir(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
