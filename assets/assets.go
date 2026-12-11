// Package assets supplies runtime assets to unkernel.
package assets

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// Release is the upstream unkernel version used by the build tools.
const Release = "v0.3.0-261208-e33fa0c"

// Source holds a file path or immutable bytes. Its zero value is unset.
type Source struct {
	path string
	data []byte
}

// File reads from path when the asset is needed.
func File(path string) Source { return Source{path: path} }

// Bytes borrows data. Keep it immutable while the source or a VM using it is in use.
func Bytes(data []byte) Source { return Source{data: data} }

// FromReader reads the remaining contents of r into a reusable source.
func FromReader(r io.Reader) (Source, error) {
	if r == nil {
		return Source{}, errors.New("asset reader is required")
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return Source{}, err
	}
	return Bytes(data), nil
}

// Path returns the path of a file-backed source, or an empty string.
func (s Source) Path() string { return s.path }

// Read returns the contents of the source. Treat the returned bytes as immutable.
func (s Source) Read() ([]byte, error) {
	if s.path != "" {
		return os.ReadFile(s.path)
	}
	if s.data == nil {
		return nil, errors.New("asset source is required")
	}
	return s.data, nil
}

// Bundle describes the assets for a VM. The kernels and desktop Wasm modules
// are uncompressed. Drivers and Mesa are gzip-compressed tar archives.
type Bundle struct {
	Kernel    Source
	SMPKernel Source
	Distro    Source
	Virgl     Source
	Wayland   Source
	Naga      Source
	Drivers   Source
	Mesa      Source
}

// Directory describes the standard asset filenames. Files are opened on demand.
func Directory(dir string) Bundle {
	return Bundle{
		Kernel:    File(filepath.Join(dir, "unkernel.wasm")),
		SMPKernel: File(filepath.Join(dir, "unkernel-smp.wasm")),
		Distro:    File(filepath.Join(dir, "alpine.erofs")),
		Virgl:     File(filepath.Join(dir, "virgl.wasm")),
		Wayland:   File(filepath.Join(dir, "wland.wasm")),
		Naga:      File(filepath.Join(dir, "kwvk-naga.wasm")),
		Drivers:   File(filepath.Join(dir, "drivers.tar.gz")),
		Mesa:      File(filepath.Join(dir, "mesa-virgl.tar.gz")),
	}
}

// ReadKernel loads the selected kernel.
func (b Bundle) ReadKernel(smp bool) ([]byte, error) {
	if smp {
		return b.SMPKernel.Read()
	}
	return b.Kernel.Read()
}
