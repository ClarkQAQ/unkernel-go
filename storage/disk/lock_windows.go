package disk

import (
	"errors"
	"golang.org/x/sys/windows"
	"os"
)

func tryLock(f *os.File) error {
	return lockByte(f, &windows.Overlapped{})
}

// Lock beyond the disk range so read-only handles keep ordinary data access.
func tryLockData(f *os.File) error {
	return lockByte(f, &windows.Overlapped{OffsetHigh: 0x7fffffff, Offset: 0xffffffff})
}
func lockByte(f *os.File, at *windows.Overlapped) error {
	e := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, at)
	if errors.Is(e, windows.ERROR_LOCK_VIOLATION) {
		return ErrInUse
	}
	return e
}
