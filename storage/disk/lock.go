package disk

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrInUse indicates another writable attachment to the same disk.
var ErrInUse = errors.New("disk already open for writing")

// Parent-directory aliases already resolve to the same sibling lock and sidecar.
func diskPath(path string) (string, error) {
	if path == "" {
		return "", fs.ErrInvalid
	}
	path = filepath.Clean(path)
	st, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return filepath.EvalSymlinks(path)
	}
	return path, nil
}
func lockWriter(path string, create bool) (*os.File, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if create {
		if _, e := os.Lstat(path); e == nil {
			return nil, &os.PathError{Op: "create", Path: path, Err: fs.ErrExist}
		} else if !errors.Is(e, fs.ErrNotExist) {
			return nil, e
		}
	}
	f, e := os.OpenFile(path+".kwlock", os.O_RDWR|os.O_CREATE, 0600)
	if e != nil {
		return nil, e
	}
	if e = tryLock(f); e != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, e)
	}
	return f, nil
}
