//go:build !darwin && !linux

package mounts

import "io/fs"

func fileID(fs.FileInfo) (uint64, bool) { return 0, false }
