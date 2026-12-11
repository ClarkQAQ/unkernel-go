//go:build darwin || linux

package disk

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
)

func tryLock(f *os.File) error {
	e := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(e, unix.EWOULDBLOCK) {
		return ErrInUse
	}
	return e
}

func tryLockData(f *os.File) error { return tryLock(f) }
