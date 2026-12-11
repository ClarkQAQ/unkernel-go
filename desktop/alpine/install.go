// Package alpine installs the musl ABI graphics drivers into an Alpine guest.
package alpine

import (
	"context"
	"fmt"

	"unkernel"
)

// Install installs the unkernel Vulkan ICD, VA driver, Vulkan loader and Wayland
// relay. With Config.GL it also installs the isolated kw-gl Mesa runtime.
func Install(ctx context.Context, vm *unkernel.VM) error {
	bundle := vm.Assets()
	drivers, err := bundle.Drivers.Read()
	if err != nil {
		return fmt.Errorf("load Alpine driver archive: %w", err)
	}
	var mesa []byte
	if vm.GL != nil {
		mesa, err = bundle.Mesa.Read()
		if err != nil {
			return fmt.Errorf("load Alpine Mesa archive: %w", err)
		}
	}
	if err := installArchive(ctx, vm, drivers); err != nil {
		return err
	}
	if vm.GL != nil {
		return installArchive(ctx, vm, mesa)
	}
	return nil
}
func installArchive(ctx context.Context, vm *unkernel.VM, archive []byte) error {
	r, err := vm.Exec(ctx, unkernel.Command{Path: "/bin/tar", Args: []string{"-xz", "-C", "/"}, User: "root"}, archive)
	if err != nil {
		return err
	}
	if r.ExitCode != 0 {
		return fmt.Errorf("install Alpine drivers: %s", r.Stderr)
	}
	return nil
}
