// Package testassets locates external assets used by integration tests.
package testassets

import (
	"os"
	"path/filepath"
	"testing"

	"unkernel/assets"
)

func Dir(t testing.TB) string {
	t.Helper()
	dir := os.Getenv("UNKERNEL_TEST_ASSETS_DIR")
	if dir == "" {
		t.Skip("set UNKERNEL_TEST_ASSETS_DIR to run tests that use unkernel assets")
	}
	path, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func Bundle(t testing.TB) assets.Bundle {
	t.Helper()
	return assets.Directory(Dir(t))
}

func Fixture(t testing.TB, name string) []byte {
	t.Helper()
	dir := os.Getenv("UNKERNEL_TEST_FIXTURES_DIR")
	if dir == "" {
		t.Skip("set UNKERNEL_TEST_FIXTURES_DIR to run tests that use guest fixtures")
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}
