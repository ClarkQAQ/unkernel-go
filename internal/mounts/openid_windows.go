package mounts

import (
	"io/fs"
	"os"
	"syscall"
)

func openFileID(file *os.File, _ string, _ fs.FileInfo) (uint64, error) {
	raw, err := file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var info syscall.ByHandleFileInformation
	var infoErr error
	if err = raw.Control(func(fd uintptr) {
		infoErr = syscall.GetFileInformationByHandle(syscall.Handle(fd), &info)
	}); err != nil {
		return 0, err
	}
	index := uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)
	return index ^ (uint64(info.VolumeSerialNumber) << 40), infoErr
}
