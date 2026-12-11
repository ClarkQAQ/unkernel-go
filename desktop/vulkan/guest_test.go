//go:build nofakecgo || cgo || windows

package vulkan_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"unkernel"
	"unkernel/desktop/alpine"
	"unkernel/desktop/vulkan"
	"unkernel/internal/testassets"
)

func TestGuestCompute(t *testing.T) {
	guestFixture(t, "UNKERNEL_VK_COMPUTE", "0 of 4096 wrong")
}
func TestGuestSets(t *testing.T)     { guestFixture(t, "UNKERNEL_VK_SETS", "vk-sets: ok") }
func TestGuestPresent(t *testing.T)  { guestFixture(t, "UNKERNEL_VK_HEADLESS", "vk-headless: ok") }
func TestGuestTriangle(t *testing.T) { guestFixture(t, "UNKERNEL_VK_TRIANGLE", "vk-triangle: ok") }
func TestGuestVertex(t *testing.T)   { guestFixture(t, "UNKERNEL_VK_FLAT", "vk-flat: ok") }
func guestFixture(t *testing.T, env, want string) {
	t.Helper()
	path := os.Getenv(env)
	if path == "" {
		t.Skip("set " + env + " to the upstream Alpine test executable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	vm, e := unkernel.Open(ctx, unkernel.Config{Assets: testassets.Bundle(t), MemoryMiB: 256, Mounts: []unkernel.Mount{{HostPath: filepath.Dir(path), GuestPath: "/test", ReadOnly: true}}})
	if e != nil {
		t.Fatal(e)
	}
	defer vm.Close()
	svc, e := vulkan.Listen(ctx, vm)
	if e != nil {
		t.Fatal(e)
	}
	defer svc.Close()
	if e = alpine.Install(ctx, vm); e != nil {
		t.Fatal(e)
	}
	r, e := vm.Exec(ctx, unkernel.Command{Path: "/test/" + filepath.Base(path), User: "root", Env: map[string]string{"KWVK_DEBUG": "1"}}, nil)
	if e != nil || r.ExitCode != 0 || !strings.Contains(string(r.Stdout), want) {
		t.Fatalf("%s exit %d: %s%s, %v", filepath.Base(path), r.ExitCode, r.Stdout, r.Stderr, e)
	}
	t.Log(string(r.Stdout))
}
