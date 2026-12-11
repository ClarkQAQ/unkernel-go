// Package media serves unkernel's ALSA playback/capture and raw V4L2 camera
// imports with the native audio and camera APIs of Windows, macOS and Linux.
package media

import (
	"context"
	"fmt"
	"github.com/tetratelabs/wazero/api"
	"math"
	"sync"
)

type Config struct {
	Playback, Microphone, Camera bool
	OutputID, InputID, CameraID  string
	// OnError is called asynchronously when a native device fails to open or stream.
	OnError func(error)
}
type Devices struct {
	soundProbed, camProbed bool
	open                   [2]bool
	cfg                    Config
	ctx                    context.Context
	cancel                 context.CancelFunc
	mu                     sync.Mutex
	closed                 bool
	wg                     sync.WaitGroup
	errMu                  sync.Mutex
	lastErr                error
	sound                  [2]*soundStream
	formats                [2]soundFormat
	cam                    *cameraStream
}

func New(cfg Config) *Devices {
	ctx, cancel := context.WithCancel(context.Background())
	return &Devices{cfg: cfg, ctx: ctx, cancel: cancel}
}
func (d *Devices) report(name string, e error) {
	err := fmt.Errorf("%s: %w", name, e)
	d.errMu.Lock()
	d.lastErr = err
	d.errMu.Unlock()
	if d.cfg.OnError != nil {
		go d.cfg.OnError(err)
	}
}
func (d *Devices) LastError() error { d.errMu.Lock(); defer d.errMu.Unlock(); return d.lastErr }
func (d *Devices) Close() error {
	d.mu.Lock()
	d.closed = true
	d.cancel()
	d.mu.Unlock()
	d.wg.Wait()
	return nil
}
func view(m api.Memory, a []uint64) []byte {
	if len(a) < 2 || m == nil || a[0] > math.MaxUint32 || a[1] > math.MaxUint32 {
		return nil
	}
	b, ok := m.Read(uint32(a[0]), uint32(a[1]))
	if !ok {
		return nil
	}
	return b
}
func (d *Devices) Call(_ context.Context, name string, m api.Memory, a []uint64) (uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	const noDevice = ^uint64(18)
	switch name {
	case "wasm_driver_sound_init":
		d.soundProbed = true
		if d.closed || !d.cfg.Playback && !d.cfg.Microphone {
			return noDevice, true
		}
		var result uint64 = 48000
		if d.cfg.Microphone {
			result |= 1 << 30
		}
		return result, true
	case "wasm_driver_sound_event", "wasm_driver_sound_capture_event":
		i := 0
		if name == "wasm_driver_sound_capture_event" {
			i = 1
		}
		if !d.closed && len(a) >= 4 {
			d.audioEvent(i, a)
		}
		return 0, true
	case "wasm_driver_sound_write":
		if d.sound[0] != nil {
			return uint64(d.sound[0].write(view(m, a))), true
		}
		return 0, true
	case "wasm_driver_sound_read":
		if d.sound[1] != nil {
			return uint64(d.sound[1].read(view(m, a))), true
		}
		return 0, true
	case "wasm_driver_camera_init":
		d.camProbed = true
		if !d.cfg.Camera || d.closed {
			return noDevice, true
		}
		return 0, true
	case "wasm_driver_camera_stream":
		if d.cam != nil {
			d.cam.cancel()
			d.cam = nil
		}
		if !d.closed && d.cfg.Camera && len(a) >= 5 && a[0] != 0 {
			d.startCamera(a)
		}
		return 0, true
	case "wasm_driver_camera_frame":
		if d.cam != nil {
			return uint64(d.cam.copyFrame(view(m, a))), true
		}
		return 0, true
	default:
		return 0, false
	}
}
