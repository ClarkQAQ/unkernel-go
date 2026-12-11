package alpine_test

import (
	"context"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"unkernel"
	"unkernel/desktop/alpine"
	"unkernel/internal/testassets"
)

// Build testdata/video.c with zig cc -target aarch64-linux-musl -dynamic and libva 2.22 headers.
func TestGuestNativeVA(t *testing.T) {
	fixture := os.Getenv("UNKERNEL_VA_FIXTURE")
	if fixture == "" {
		t.Skip("set UNKERNEL_VA_FIXTURE to the cross-built video.c executable")
	}
	bundle := testassets.Bundle(t)
	binary, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	vm, err := unkernel.Open(ctx, unkernel.Config{Assets: bundle, MemoryMiB: 256, Video: true})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err = alpine.Install(ctx, vm); err != nil {
		t.Fatal(err)
	}
	res, err := vm.Exec(ctx, unkernel.Command{Path: "/bin/sh", Args: []string{"-c", "cat > /tmp/va-test && chmod +x /tmp/va-test && exec /tmp/va-test"}, User: "root"}, binary)
	if err != nil || res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "all 6144 samples verified") {
		t.Fatalf("exit=%d stdout=%s stderr=%s error=%v", res.ExitCode, res.Stdout, res.Stderr, err)
	}
	t.Log(string(res.Stdout))
}

// Use upstream va/test/va-decode.c cross-built unmodified as a dynamic aarch64-musl executable.
// The reference file is libvpx's .webm.md5 for the input converted to an IVF container.
func TestGuestVP9(t *testing.T) {
	paths := []string{os.Getenv("UNKERNEL_VP9_FIXTURE"), os.Getenv("UNKERNEL_VP9_IVF"), os.Getenv("UNKERNEL_VP9_MD5")}
	if paths[0] == "" || paths[1] == "" || paths[2] == "" {
		t.Skip("set UNKERNEL_VP9_FIXTURE, UNKERNEL_VP9_IVF and UNKERNEL_VP9_MD5")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	vm, err := unkernel.Open(ctx, unkernel.Config{Assets: testassets.Bundle(t), MemoryMiB: 512, Video: true})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err = alpine.Install(ctx, vm); err != nil {
		t.Fatal(err)
	}
	for i, path := range paths[:2] {
		b, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		target := []string{"/tmp/va-decode", "/tmp/input.ivf"}[i]
		r, e := vm.Exec(ctx, unkernel.Command{Path: "/bin/sh", Args: []string{"-c", "cat > " + target}, User: "root"}, b)
		if e != nil || r.ExitCode != 0 {
			t.Fatalf("copy: %v %s", e, r.Stderr)
		}
	}
	r, e := vm.Exec(ctx, unkernel.Command{Path: "/bin/sh", Args: []string{"-c", "chmod +x /tmp/va-decode && exec /tmp/va-decode -d /usr/lib/dri/kw_drv_video.so /tmp/input.ivf"}, User: "root"}, nil)
	if e != nil || r.ExitCode != 0 {
		t.Fatalf("VP9 exit=%d err=%v stdout=%s stderr=%s", r.ExitCode, e, r.Stdout, r.Stderr)
	}
	ref, e := os.ReadFile(paths[2])
	if e != nil {
		t.Fatal(e)
	}
	var want []string
	for _, line := range strings.Split(strings.TrimSpace(string(ref)), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			want = append(want, fields[0])
		}
	}
	got := regexp.MustCompile(`\b[0-9a-f]{32}\b`).FindAllString(string(r.Stdout), -1)
	if !slices.Equal(want, got) {
		t.Fatalf("reference=%v output=%s", want, r.Stdout)
	}
	t.Logf("%d VP9 frames matched libvpx reference hashes", len(got))
}

// Requires a persistent Alpine data disk containing ffmpeg and libva.
func TestGuestFFmpegVA(t *testing.T) {
	disk, clip, md5file := os.Getenv("UNKERNEL_VA_DISK"), os.Getenv("UNKERNEL_VA_CLIP"), os.Getenv("UNKERNEL_VA_MD5")
	if disk == "" || clip == "" || md5file == "" {
		t.Skip("set UNKERNEL_VA_DISK, UNKERNEL_VA_CLIP and UNKERNEL_VA_MD5")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	vm, err := unkernel.Open(ctx, unkernel.Config{Assets: testassets.Bundle(t), MemoryMiB: 768, DataFile: disk, GPU: true, Video: true})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err = alpine.Install(ctx, vm); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(clip)
	if err != nil {
		t.Fatal(err)
	}
	script := "set -e; cat > /tmp/test.clip; export LIBVA_DRIVER_NAME=kw LIBVA_DRIVERS_PATH=/usr/lib/dri; exec ffmpeg -v verbose -hwaccel vaapi -hwaccel_output_format vaapi -vaapi_device /dev/dri/renderD128 -i /tmp/test.clip -vf hwdownload,format=nv12 -f framemd5 -"
	r, err := vm.Exec(ctx, unkernel.Command{Path: "/bin/sh", Args: []string{"-c", script}, User: "root"}, b)
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("FFmpeg exit %d: %v\n%s", r.ExitCode, err, r.Stderr)
	}
	if !strings.Contains(string(r.Stderr), "pixfmt:vaapi") {
		t.Fatalf("FFmpeg did not pass VA surfaces to hwdownload: %s", r.Stderr)
	}
	ref, err := os.ReadFile(md5file)
	if err != nil {
		t.Fatal(err)
	}
	hash := regexp.MustCompile(`\b[0-9a-f]{32}\b`)
	want := hash.FindAllString(string(ref), -1)
	got := hash.FindAllString(string(r.Stdout), -1)
	if len(got) == 0 || !slices.Equal(got, want) {
		t.Fatalf("expected %v; got %v\n%s", want, got, r.Stderr)
	}
	t.Logf("%d FFmpeg NV12 output frames verified", len(got))
}
