package cliassets

import (
	"fmt"
	"os"
	"path/filepath"

	"unkernel/assets"
)

// Bundle resolves the CLI asset directory next to the executable by default.
func Bundle(dir string) (assets.Bundle, error) {
	if dir == "" {
		executable, err := os.Executable()
		if err != nil {
			return assets.Bundle{}, fmt.Errorf("locate executable for assets: %w", err)
		}
		executable, err = filepath.EvalSymlinks(executable)
		if err != nil {
			return assets.Bundle{}, fmt.Errorf("resolve executable for assets: %w", err)
		}
		dir = filepath.Join(filepath.Dir(executable), "assets")
	}
	return assets.Directory(dir), nil
}
