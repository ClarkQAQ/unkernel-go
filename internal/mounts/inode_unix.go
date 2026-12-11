//go:build darwin || linux

package mounts

import (
	"io/fs"
	"syscall"
)

func fileID(st fs.FileInfo) (uint64, bool) {
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return s.Ino ^ (uint64(s.Dev) << 40), true
}
