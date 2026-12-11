package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"github.com/shibukawa/hwcamera"
	"github.com/tetratelabs/wazero/api"
	"os"
	"testing"
	"time"
)

type linear struct {
	api.Memory
	data []byte
}

func (m *linear) Read(off, n uint32) ([]byte, bool) {
	if uint64(off)+uint64(n) > uint64(len(m.data)) {
		return nil, false
	}
	return m.data[off : off+n], true
}
func TestDeviceABI(t *testing.T) {
	d := New(Config{})
	defer d.Close()
	ctx := context.Background()
	for _, n := range []string{"wasm_driver_sound_init", "wasm_driver_camera_init"} {
		r, ok := d.Call(ctx, n, nil, nil)
		if !ok || int64(r) != -19 {
			t.Fatal(n, r, ok)
		}
	}
	m := &linear{data: make([]byte, 128)}
	d = New(Config{Playback: true, Microphone: true, Camera: true})
	defer d.Close()
	r, _ := d.Call(ctx, "wasm_driver_sound_init", m, nil)
	if r != 48000|1<<30 {
		t.Fatal("sound capabilities", r)
	}
	if r, _ = d.Call(ctx, "wasm_driver_camera_init", m, nil); r != 0 {
		t.Fatal("camera raw capabilities", r)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	f := soundFormat{rate: 48000, channels: 2, bytes: 1}
	input := &soundStream{soundFormat: f, buf: make([]int16, 16), wake: make(chan struct{}, 1), cancel: cancel}
	d.sound[0] = input
	d.sound[1] = input
	copy(m.data, []byte{0, 128, 64, 255})
	if r, _ := d.Call(ctx, "wasm_driver_sound_write", m, []uint64{0, 4}); r != 2 {
		t.Fatal("frame delay", r)
	}
	if r, _ := d.Call(ctx, "wasm_driver_sound_read", m, []uint64{10, 4}); r != 4 || !bytes.Equal(m.data[:4], m.data[10:14]) {
		t.Fatal("capture", r, m.data[10:14])
	}
	input.bytes = 2
	binary.LittleEndian.PutUint32(m.data[:4], 0x7fff8000)
	d.Call(ctx, "wasm_driver_sound_write", m, []uint64{0, 4})
	d.Call(ctx, "wasm_driver_sound_read", m, []uint64{10, 4})
	if !bytes.Equal(m.data[:4], m.data[10:14]) {
		t.Fatal("signed PCM encoding")
	}
}
func TestCameraPacking(t *testing.T) {
	s := cameraStream{width: 4, height: 2, fourcc: nv12}
	frame := hwcamera.Frame{Width: 2, Height: 2, Planes: [][]byte{{1, 2, 0xee, 3, 4, 0xee}, {5, 6, 0xee}}, Strides: []int{3, 3}}
	b := make([]byte, 12)
	if !s.pack(b, &frame) || !bytes.Equal(b, []byte{1, 1, 2, 2, 3, 3, 4, 4, 5, 6, 5, 6}) {
		t.Fatalf("stride or scale %v", b)
	}
	frame.Planes[0] = nil
	if s.pack(b, &frame) {
		t.Fatal("short frame accepted")
	}
}
func TestNativeMedia(t *testing.T) {
	if os.Getenv("UNKERNEL_MEDIA_HARDWARE") != "1" {
		t.Skip("set UNKERNEL_MEDIA_HARDWARE=1 on a host with a camera, microphone and output")
	}
	d := New(Config{Playback: true, Microphone: true, Camera: true})
	defer d.Close()
	ctx := context.Background()
	m := &linear{data: make([]byte, 320*240*3/2)}
	for _, n := range []string{"wasm_driver_sound_event", "wasm_driver_sound_capture_event"} {
		d.Call(ctx, n, m, []uint64{2, 48000, 2, 2})
		d.Call(ctx, n, m, []uint64{3, 0, 0, 0})
	}
	d.Call(ctx, "wasm_driver_sound_write", m, []uint64{0, 480 * 4})
	d.Call(ctx, "wasm_driver_camera_stream", m, []uint64{uint64(nv12), 320, 240, 1, 30})
	deadline := time.Now().Add(10 * time.Second)
	haveMic, haveCamera := false, false
	for time.Now().Before(deadline) {
		if err := d.LastError(); err != nil {
			t.Fatal(err)
		}
		if n, _ := d.Call(ctx, "wasm_driver_sound_read", m, []uint64{0, 480 * 4}); n > 0 {
			haveMic = true
		}
		if n, _ := d.Call(ctx, "wasm_driver_camera_frame", m, []uint64{0, uint64(len(m.data))}); int(n) == len(m.data) {
			haveCamera = true
		}
		if haveMic && haveCamera {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("device timeout: microphone=%v camera=%v", haveMic, haveCamera)
}
