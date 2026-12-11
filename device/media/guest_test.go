package media_test

import (
	"context"
	"os"
	"testing"
	"time"

	"unkernel"
	"unkernel/device/media"
	"unkernel/internal/testassets"
)

func TestGuestALSAPlayback(t *testing.T) {
	disk := os.Getenv("UNKERNEL_AUDIO_DISK")
	if disk == "" {
		t.Skip("set UNKERNEL_AUDIO_DISK to an Alpine data disk with FFmpeg on a host with audio output")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	vm, err := unkernel.Open(ctx, unkernel.Config{Assets: testassets.Bundle(t), DataFile: disk, Media: media.Config{Playback: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	cmd := unkernel.Command{Path: "/usr/bin/ffmpeg", User: "root", Args: []string{
		"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-t", "0.5", "-c:a", "pcm_s16le", "-f", "alsa", "hw:0,0",
	}}
	r, err := vm.Exec(ctx, cmd, nil)
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("guest ALSA: exit=%d error=%v stderr=%s", r.ExitCode, err, r.Stderr)
	}
	if err := vm.Media.LastError(); err != nil {
		t.Fatal(err)
	}
}
