package unkernel

import (
	"encoding/json"
	"testing"

	"unkernel/storage/snapshot"
)

func TestHardwareRenderer(t *testing.T) {
	for _, name := range []string{"", " ", "llvmpipe (LLVM 22)", "SwiftShader Device", "GDI Generic", "softpipe", "Apple Software Renderer", "lavapipe"} {
		if hardwareRenderer(name) {
			t.Errorf("accepted software renderer %q", name)
		}
	}
	if !hardwareRenderer("Apple M5 Pro") {
		t.Fatal("rejected hardware renderer")
	}
}

func TestGPUMode(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		want GPUMode
	}{
		{Config{}, GPUAuto},
		{Config{GL: true, GPU: true}, GPUVirgl},
		{Config{GPU: true}, GPUSoftware},
		{Config{GPUMode: GPUOff}, GPUOff},
		{Config{Restore: &snapshot.Image{}}, GPUOff},
		{Config{Restore: gpuSnapshot("null")}, GPUSoftware},
		{Config{Restore: gpuSnapshot(`{"transport":[{"features":"4294967298"}]}`)}, GPUSoftware},
		{Config{Restore: gpuSnapshot(`{"transport":[{"features":"4294967299"}]}`)}, GPUVirgl},
	} {
		if got, err := tc.cfg.gpuMode(); err != nil || got != tc.want {
			t.Errorf("mode %q, expected %q, error %v", got, tc.want, err)
		}
	}
	for _, cfg := range []Config{{GPUMode: "unknown"}, {Restore: gpuSnapshot(`{}`)}} {
		if _, err := cfg.gpuMode(); err == nil {
			t.Error("invalid GPU mode accepted")
		}
	}
}

func gpuSnapshot(raw string) *snapshot.Image {
	return &snapshot.Image{Devices: map[string]json.RawMessage{"gpu": json.RawMessage(raw)}}
}
