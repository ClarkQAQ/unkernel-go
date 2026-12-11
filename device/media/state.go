package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	audio "github.com/ciranda-dev/kolo-audio"
	"github.com/shibukawa/hwcamera"
)

type DeviceInfo struct {
	ID, Name string
	Default  bool
}
type DeviceList struct {
	Devices []DeviceInfo
	Err     error
}
type Status struct{ Playback, Microphone, Camera DeviceList }

// Probe enumerates hardware without starting a recording or playback stream.
func Probe(ctx context.Context) Status {
	var p Status
	for kind, dst := range map[audio.Kind]*DeviceList{audio.Playback: &p.Playback, audio.Capture: &p.Microphone} {
		items, e := audio.Devices(kind)
		dst.Err = e
		for _, i := range items {
			dst.Devices = append(dst.Devices, DeviceInfo{i.ID, i.Name, i.Default})
		}
	}
	items, e := hwcamera.Devices(ctx)
	p.Camera.Err = e
	for _, i := range items {
		p.Camera.Devices = append(p.Camera.Devices, DeviceInfo{i.ID, i.Name, i.Default})
	}
	return p
}

type pcmFormat struct {
	Rate       int `json:"rate"`
	Channels   int `json:"channels"`
	Format     int `json:"format"`
	FrameBytes int `json:"frameBytes"`
}
type pcmState struct {
	Open    bool       `json:"open"`
	Playing bool       `json:"playing"`
	Format  *pcmFormat `json:"format"`
}
type pcmSnapshot struct {
	State pcmState `json:"state"`
}
type camFormat struct {
	PixelFormat string  `json:"pixelFormat"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	FPS         float64 `json:"fps"`
	Bytes       int     `json:"bytes"`
}
type camSnapshot struct {
	Format     *camFormat `json:"format"`
	Compressed []string   `json:"compressed,omitempty"`
}

func (d *Devices) SaveState(dst map[string]json.RawMessage) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, key := range []string{"sound", "soundIn"} {
		if i == 0 && !d.cfg.Playback || i == 1 && !d.cfg.Microphone {
			continue
		}
		if !d.soundProbed {
			dst[key] = json.RawMessage("null")
			continue
		}
		f := d.formats[i]
		s := pcmState{Open: d.open[i], Playing: d.sound[i] != nil}
		if f.rate != 0 {
			s.Format = &pcmFormat{f.rate, f.channels, f.bytes, f.channels * f.bytes}
		}
		dst[key], _ = json.Marshal(pcmSnapshot{s})
	}
	if d.cfg.Camera {
		if !d.camProbed {
			dst["camera"] = json.RawMessage("null")
			return
		}
		var s camSnapshot
		if c := d.cam; c != nil {
			s.Format = &camFormat{map[uint32]string{i420: "I420", nv12: "NV12", yuyv: "YUYV"}[c.fourcc], c.width, c.height, c.fps, c.width * c.height * 3 / 2}
			if c.fourcc == yuyv {
				s.Format.Bytes = c.width * c.height * 2
			}
		}
		dst["camera"], _ = json.Marshal(s)
	}
}
func (d *Devices) RestoreState(src map[string]json.RawMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var sounds [2]pcmSnapshot
	for i, key := range []string{"sound", "soundIn"} {
		if b := src[key]; len(b) != 0 && string(b) != "null" {
			if i == 0 && !d.cfg.Playback || i == 1 && !d.cfg.Microphone {
				return fmt.Errorf("snapshot requires %s", key)
			}
			d.soundProbed = true
			if e := json.Unmarshal(b, &sounds[i]); e != nil {
				return e
			}
			s := sounds[i].State
			if s.Playing && (!s.Open || s.Format == nil) {
				return errors.New("invalid snapshot PCM state")
			}
			if f := s.Format; f != nil && (f.Rate < 8000 || f.Rate > 48000 || f.Channels < 1 || f.Channels > 2 || (f.Format != 1 && f.Format != 2) || f.FrameBytes != f.Channels*f.Format) {
				return errors.New("invalid snapshot PCM format")
			}
		}
	}
	var c camSnapshot
	code := uint32(0)
	if b := src["camera"]; len(b) > 0 && string(b) != "null" {
		if !d.cfg.Camera {
			return errors.New("snapshot requires camera")
		}
		d.camProbed = true
		if e := json.Unmarshal(b, &c); e != nil {
			return e
		}
		if len(c.Compressed) > 0 {
			return errors.New("camera snapshot requires compressed capture")
		}
		if f := c.Format; f != nil {
			code = map[string]uint32{"I420": i420, "NV12": nv12, "YUYV": yuyv}[f.PixelFormat]
			if code == 0 || f.Width <= 0 || f.Height <= 0 || f.FPS <= 0 || f.FPS > 1000 {
				return errors.New("invalid snapshot camera format")
			}
		}
	}
	for i, ss := range sounds {
		s := ss.State
		d.audioEvent(i, []uint64{0, 0, 0, 0})
		if s.Open {
			d.audioEvent(i, []uint64{1, 0, 0, 0})
			if f := s.Format; f != nil {
				d.audioEvent(i, []uint64{2, uint64(f.Rate), uint64(f.Channels), uint64(f.Format)})
			}
			if s.Playing {
				d.audioEvent(i, []uint64{3, 0, 0, 0})
			}
		}
	}
	if d.cam != nil {
		d.cam.cancel()
		d.cam = nil
	}
	if f := c.Format; f != nil {
		d.startCamera([]uint64{uint64(code), uint64(f.Width), uint64(f.Height), 1000, uint64(f.FPS * 1000)})
	}
	return nil
}
