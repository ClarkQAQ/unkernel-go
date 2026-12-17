//go:build nofakecgo || cgo || windows

package main

import (
	"path/filepath"
	"testing"

	"unkernel/network"
)

func TestWindowConfig(t *testing.T) {
	cfg, err := parseConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GPUMode.String() != "auto" || cfg.GL || cfg.MemoryMiB != 2048 || cfg.CPUs != 1 || cfg.Wayland.Width != 1280 || cfg.Wayland.Height != 800 ||
		cfg.Network == nil || cfg.Network.Mode != network.Direct || cfg.DataDir != "" || cfg.DataFile != "" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if filepath.Base(cfg.Assets.Distro.Path()) != "window.erofs" {
		t.Fatal(cfg.Assets.Distro.Path())
	}
	cfg, err = parseConfig([]string{"--assets-dir", "local", "--net", "off", "--cpus", "2", "--memory", "1024",
		"--width", "960", "--height", "600", "--cache-dir", "cache", "--disk-dir", "saved"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Assets.Distro.Path() != filepath.Join("local", "window.erofs") || cfg.Network != nil ||
		cfg.Wayland.Width != 960 || cfg.Wayland.Height != 600 || cfg.MemoryMiB != 1024 ||
		cfg.CPUs != 2 || cfg.CacheDir != "cache" || cfg.DataDir != "saved" {
		t.Fatalf("unexpected overrides: %+v", cfg)
	}
}

func TestInvalidWindowConfig(t *testing.T) {
	for _, args := range [][]string{
		{"--renderer", "invalid"}, {"--net", "invalid"}, {"--width", "0"}, {"--height", "-1"}, {"--cpus", "0"}, {"--memory", "0"},
		{"--disk", "saved.raw", "--disk-dir", "saved"}, {"foot"},
	} {
		if _, err := parseConfig(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestRenderers(t *testing.T) {
	for _, mode := range []string{"auto", "software", "virgl", "off"} {
		cfg, err := parseConfig([]string{"--renderer", mode})
		if err != nil || cfg.GPUMode.String() != mode {
			t.Fatalf("%s: %+v %v", mode, cfg, err)
		}
	}
}
