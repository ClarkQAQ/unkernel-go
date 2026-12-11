package assets_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"

	"unkernel/assets"
)

func TestSources(t *testing.T) {
	want := []byte("asset")
	path := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(path, want, 0600); err != nil {
		t.Fatal(err)
	}
	reader, err := assets.FromReader(bytes.NewReader(want))
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range []struct {
		name string
		data assets.Source
	}{
		{"file", assets.File(path)},
		{"bytes", assets.Bytes(want)},
		{"reader", reader},
	} {
		t.Run(source.name, func(t *testing.T) {
			for range 2 {
				got, err := source.data.Read()
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("Read() = %q, %v", got, err)
				}
			}
		})
	}
}

func TestSourceReaderError(t *testing.T) {
	want := errors.New("unreadable asset")
	if _, err := assets.FromReader(iotest.ErrReader(want)); !errors.Is(err, want) {
		t.Fatalf("FromReader() error = %v", err)
	}
}
