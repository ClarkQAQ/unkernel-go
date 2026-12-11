package disk

import (
	"golang.org/x/sys/windows"
	"os"
	"unsafe"
)

func prepareSparse(f *os.File) error {
	var n uint32
	return windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &n, nil)
}
func punch(f *os.File, off, n int64) error {
	arg := [2]int64{off, off + n}
	var out uint32
	return windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_ZERO_DATA, (*byte)(unsafe.Pointer(&arg)), 16, nil, 0, &out, nil)
}
func syncDir(string) error { return nil }
