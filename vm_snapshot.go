package unkernel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"unkernel/desktop/display"
	"unkernel/device/serial"
	"unkernel/guest/shm"
	"unkernel/internal/mounts"
	"unkernel/storage/disk"
	"unkernel/storage/snapshot"
)

// The upstream distro identifier includes cyrb53 over the first 64 KiB.
func distroState(d disk.Device, fromAssets bool) (snapshot.Disk, error) {
	head := make([]byte, min(d.Size(), 65536))
	if _, err := d.ReadAt(head, 0); err != nil {
		return snapshot.Disk{}, err
	}
	if len(head) < 1160 {
		return snapshot.Disk{}, errors.New("distro superblock missing")
	}
	sb := head[1024:]
	var fs string
	var uuid, label []byte
	switch {
	case binary.LittleEndian.Uint32(sb) == 0xe0f5e1e2:
		fs = "erofs"
		uuid, label = sb[48:64], sb[64:80]
	case binary.LittleEndian.Uint16(sb[56:]) == 0xef53:
		fs = "ext4"
		uuid, label = sb[104:120], sb[120:136]
	default:
		return snapshot.Disk{}, errors.New("unsupported distro superblock")
	}
	h1, h2 := uint32(0xdeadbeef), uint32(0x41c6ce57)
	for _, c := range head {
		h1 = (h1 ^ uint32(c)) * 2654435761
		h2 = (h2 ^ uint32(c)) * 1597334677
	}
	h1 = (h1^(h1>>16))*2246822507 ^ (h2^(h2>>13))*3266489909
	h2 = (h2^(h2>>16))*2246822507 ^ (h1^(h1>>13))*3266489909
	s := snapshot.Disk{Name: "distro", Identity: fmt.Sprintf("distro %s size=%d uuid=%x label=%s head=%014x", fs, d.Size(), uuid, strings.TrimRight(string(label), "\x00"), uint64(h2&2097151)<<32|uint64(h1))}
	hash := sha256.New()
	if _, err := io.Copy(hash, io.NewSectionReader(d, 0, d.Size())); err != nil {
		return s, err
	}
	s.Stamp = fmt.Sprintf("sha256=%x", hash.Sum(nil))
	const alpineStamp = "sha256=dc82c43f120ba8e0ff9444dc80da489519c8e97fcd9c979b99630e12f297046a"
	if fromAssets && s.Stamp == alpineStamp {
		s.Name = "alpine.erofs"
	}
	return s, nil
}

type statefulDisk interface {
	SnapshotState() (snapshot.Disk, error)
	SnapshotSeal() (snapshot.Disk, error)
}

func (vm *VM) diskStates(seal bool) ([]snapshot.Disk, error) {
	root, err := distroState(vm.disks[0], vm.distroFromAssets)
	if err != nil {
		return nil, err
	}
	states := []snapshot.Disk{root}
	for i, d := range vm.disks[1:] {
		s, ok := d.(statefulDisk)
		if !ok {
			return nil, fmt.Errorf("disk %d does not support snapshots", i+1)
		}
		var state snapshot.Disk
		if seal {
			state, err = s.SnapshotSeal()
		} else {
			state, err = s.SnapshotState()
		}
		if err != nil {
			return nil, err
		}
		states = append(states, state)
	}
	return states, nil
}

type socketState struct {
	CID    uint32          `json:"guestCid"`
	Max    uint32          `json:"rxMax"`
	Mounts json.RawMessage `json:"mounts,omitempty"`
}
type networkState struct {
	ProxyNames []string `json:"goProxyNames,omitempty"`
	MAC        [6]uint8 `json:"mac"`
}

// Snapshot parks guest tasks, seals the disks, and returns a KWSNAP1 image.
// The guest continues once the image has been captured.
func (vm *VM) Snapshot(ctx context.Context) (*snapshot.Image, error) {
	deadline := time.Now().Add(time.Second)
	for {
		image, err := vm.capture(ctx)
		if !errors.Is(err, errPendingIO) || time.Now().After(deadline) {
			return image, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

var errPendingIO = errors.New("device I/O in flight at snapshot point")

func (vm *VM) capture(ctx context.Context) (*snapshot.Image, error) {
	vm.mountMu.Lock()
	defer vm.mountMu.Unlock()
	var result *snapshot.Image
	// If ctx expires during capture the callback may still be unwinding.
	r := make(chan *snapshot.Image, 1)
	err := vm.machine.Snapshot(ctx, func(s *snapshot.Image) error {
		cid, max, ready, busy := vm.sockets.Snapshot()
		if busy || (vm.nic != nil && vm.nic.Queued()) {
			return errPendingIO
		}
		s.Devices = make(map[string]json.RawMessage)
		s.Devices["vsock"] = json.RawMessage("null")
		if ready {
			mountState, err := vm.mounts.Save()
			if err != nil {
				return err
			}
			s.Devices["vsock"], _ = json.Marshal(socketState{CID: cid, Max: max, Mounts: mountState})
		}
		if vm.nic != nil {
			s.Devices["network"], _ = json.Marshal(networkState{MAC: vm.nic.MAC(), ProxyNames: vm.nic.ProxyNames()})
		}
		if vm.GPU != nil {
			if err := vm.GPU.SaveState(s.Devices); err != nil {
				return err
			}
		}
		if vm.Bluetooth != nil {
			if err := vm.Bluetooth.SaveState(s.Devices); err != nil {
				return errors.Join(errPendingIO, err)
			}
		}
		if vm.USB != nil {
			if err := vm.USB.SaveState(s.Devices); err != nil {
				return errors.Join(errPendingIO, err)
			}
		}
		if vm.serial != nil {
			s.Devices["serial"], _ = json.Marshal(vm.serial.Snapshot())
		}
		if vm.Media != nil {
			vm.Media.SaveState(s.Devices)
		}
		if vm.Display != nil {
			d, i := vm.Display.Snapshot()
			s.Devices["display"], _ = json.Marshal(d)
			s.Devices["input"], _ = json.Marshal(i)
		}
		if vm.SHM != nil {
			st, e := vm.SHM.Snapshot()
			if e != nil {
				return e
			}
			s.Devices["shm"], _ = json.Marshal(st)
		}
		states, err := vm.diskStates(true)
		if err != nil {
			return err
		}
		s.Disks = states
		if sessions := vm.Sessions(); len(sessions) > 0 {
			s.TTYs, _ = json.Marshal(sessions)
		}
		r <- s
		return nil
	})
	if err == nil {
		result = <-r
	}
	return result, err
}
func (vm *VM) prepareRestore(s *snapshot.Image, cfg []Mount) error {
	if err := vm.restoreTerminals(s.TTYs); err != nil {
		return err
	}
	states, err := vm.diskStates(false)
	if err != nil {
		return err
	}
	if len(states) != len(s.Disks) {
		return errors.New("snapshot disk count mismatch")
	}
	for i, state := range states {
		old := s.Disks[i]
		if state.Identity != old.Identity || state.Gen != old.Gen || state.Stamp != old.Stamp {
			return fmt.Errorf("snapshot disk %d identity, generation or stamp mismatch", i)
		}
	}
	for k := range s.Devices {
		switch k {
		case "vsock", "network", "shm", "display", "input", "sound", "soundIn", "camera", "serial", "usb", "bluetooth", "gpu":
		default:
			return fmt.Errorf("unsupported snapshot device %q", k)
		}
	}
	if _, ok := s.Devices["gpu"]; ok != (vm.GPU != nil) {
		return errors.New("snapshot GPU configuration mismatch")
	}
	if vm.GPU != nil {
		if err = vm.GPU.RestoreState(s.Devices); err != nil {
			return err
		}
	}
	if vm.Bluetooth != nil {
		if err = vm.Bluetooth.RestoreState(s.Devices); err != nil {
			return err
		}
	}
	if vm.USB != nil {
		if err = vm.USB.RestoreState(s.Devices); err != nil {
			return err
		}
	}
	if vm.serial != nil {
		if raw := s.Devices["serial"]; raw != nil && string(raw) != "null" {
			var st serial.State
			if err = json.Unmarshal(raw, &st); err != nil {
				return err
			}
			if err = vm.serial.Restore(st); err != nil {
				return err
			}
		}
	}
	var mediaKeys = map[string]json.RawMessage{}
	if vm.Media != nil {
		vm.Media.SaveState(mediaKeys)
	}
	for _, k := range []string{"sound", "soundIn", "camera"} {
		_, saved := s.Devices[k]
		_, current := mediaKeys[k]
		if saved != current {
			return fmt.Errorf("snapshot %s configuration mismatch", k)
		}
	}
	if vm.Media != nil {
		if err = vm.Media.RestoreState(s.Devices); err != nil {
			return err
		}
	}
	disp, found := s.Devices["display"]
	if found != (vm.Display != nil) {
		return errors.New("snapshot display configuration mismatch")
	}
	if found {
		var ds display.State
		var is display.InputState
		if err = json.Unmarshal(disp, &ds); err != nil {
			return err
		}
		if raw := s.Devices["input"]; raw != nil {
			if err = json.Unmarshal(raw, &is); err != nil {
				return err
			}
		}
		if ds.Offered.Width != 0 {
			if err = vm.Display.Restore(ds, is, s.MemoryBytes); err != nil {
				return err
			}
		}
	}
	sh, found := s.Devices["shm"]
	if found != (vm.SHM != nil) {
		return errors.New("snapshot shared memory configuration mismatch")
	}
	if found {
		var st shm.State
		if err = json.Unmarshal(sh, &st); err != nil {
			return err
		}
		if err = vm.SHM.Restore(st, s.MemoryBytes); err != nil {
			return err
		}
	}
	raw, ok := s.Devices["vsock"]
	if !ok {
		return errors.New("snapshot lacks vsock device")
	}
	if !bytes.Equal(raw, []byte("null")) {
		var v socketState
		if err = json.Unmarshal(raw, &v); err != nil {
			return err
		}
		if vm.sockets.Init(v.CID, v.Max) != 0 {
			return errors.New("invalid snapshot vsock limits")
		}
		bindings := map[string]mounts.Binding{}
		for _, m := range cfg {
			bindings[path.Clean(m.GuestPath)] = mounts.Binding{HostPath: m.HostPath, ReadOnly: m.ReadOnly}
		}
		if err = vm.mounts.Restore(v.Mounts, bindings); err != nil {
			return err
		}
	}
	raw, ok = s.Devices["network"]
	if ok != (vm.nic != nil) {
		return errors.New("snapshot network configuration mismatch")
	}
	if ok && !bytes.Equal(raw, []byte("null")) {
		var n networkState
		if err = json.Unmarshal(raw, &n); err != nil {
			return err
		}
		if n.MAC != vm.nic.MAC() {
			return errors.New("snapshot MAC mismatch")
		}
		return vm.nic.RestoreProxyNames(n.ProxyNames)
	}
	return nil
}
