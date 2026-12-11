//go:build !windows

package mounts

import (
	"io/fs"
	"os"
)

func openFileID(_ *os.File, name string, st fs.FileInfo) (uint64, error) {
	return inode(name, st), nil
}
