# unkernel-go

Run the unkernel Linux kernel and Alpine 3.24.4 aarch64 inside a Go process. The host runs the WebAssembly kernel with wazero and builds with CGO disabled. Guest assets come from [unkernel v0.3.0-261208-e33fa0c](https://github.com/pithings/unkernel/tree/v0.3.0-261208-e33fa0c). Once the assets are available locally, the guest can boot offline.

## CLI

From the repository root, use Go 1.27.3 or later and Python 3.11 or later. The first command prepares the pinned guest assets in `dist/assets`. The second builds the host tools.

```sh
python3 tools/build.py assets
python3 tools/build.py build
bin="dist/bin/$(go env GOOS)-$(go env GOARCH)"

"$bin/unkernel" run --assets-dir dist/assets -- /bin/sh -c 'cat /etc/alpine-release && uname -m'
"$bin/unkernel" shell --assets-dir dist/assets --disk alpine.raw
"$bin/unkernel" shell --assets-dir dist/assets --disk-dir alpine-data
"$bin/unkernel" shell --assets-dir dist/assets --mount "$PWD:/work" --socks5 socks5://127.0.0.1:1080
"$bin/unkernel" run --assets-dir dist/assets --net off --cpus 2 -- /bin/cat /proc/cpuinfo
"$bin/unkernel" run --assets-dir dist/assets --save alpine.snap -- /bin/sh -c 'echo saved >/tmp/message'
"$bin/unkernel" run --assets-dir dist/assets --restore alpine.snap -- /bin/cat /tmp/message
```

On Windows, use the corresponding `.exe` files. For archives that run with a sibling `assets/` directory, see the [build and packaging guide](docs/build.md).

`run` forwards standard input, output, error, and the guest exit code. An interactive `shell` uses a PTY and tracks the terminal size. The CLI connects directly to the network by default. SDK callers enable networking through `Config.Network`. The first boot compiles the kernel and subsequent runs reuse the user's compilation cache. Override the cache location with `--cache-dir`.

| Use case | Option | Storage |
| --- | --- | --- |
| Persistent root disk | `--disk alpine.raw` | Creates a 4 GiB sparse ext4 image from the kernel's disk template and allocates host space on demand |
| Directory-backed root disk | `--disk-dir alpine-data` | Creates a disk in a new or empty directory, stores data in 8 MiB extents, and reads absent extents as zeroes |
| Shared host files | `--mount HOST:/work[:ro]` | Shares a host directory over 9P. Repeat the option to mount multiple directories. Use `:ro` for read-only access |
| Temporary guest | Omit disk options | Releases the writable root overlay when the VM closes |

SOCKS5 supports TCP CONNECT, username and password authentication, and UDP ASSOCIATE. Guest A queries can map to temporary IPv4 addresses so the proxy receives the original domain name on connection. UDP requires proxy support for UDP ASSOCIATE. Use `--wisp wss://HOST/PATH` for a Wisp proxy.

## SDK

To use a local checkout from another Go module, set up a module replacement.

```sh
go mod edit -require=unkernel@v0.0.0 -replace=unkernel=/absolute/path/to/unkernel-go
```

Save the following example, then run `go mod tidy`. It supplies the prepared guest assets when opening a VM.

```go
package main

import (
	"context"
	"fmt"
	"log"

	"unkernel"
	"unkernel/assets"
	"unkernel/network"
)

func main() {
	ctx := context.Background()
	vm, err := unkernel.Open(ctx, unkernel.Config{
		Assets:    assets.Directory("/absolute/path/to/assets"),
		MemoryMiB: 256,
		DataFile:  "alpine.raw",
		Network:   &network.Config{Mode: network.Direct},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer vm.Close()

	result, err := vm.Exec(ctx, unkernel.Command{
		Path: "/bin/sh",
		Args: []string{"-c", "cat /etc/alpine-release"},
		User: "root",
	}, nil)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%sExit code: %d\n", result.Stdout, result.ExitCode)

	if err := vm.Sync(ctx); err != nil {
		log.Fatal(err)
	}
}
```

- `assets.Bundle` can also supply individual files, byte slices, or readers. `Config.Kernel` and `Config.Distro` can override the boot assets. See the [asset layout and SDK inputs](docs/build.md#sdk-asset-inputs).
- `Spawn` exposes streaming pipes, signals, and PTYs. `Attach` reconnects to a detached terminal by session ID.
- `Mount` and `Unmount` manage host directories on a running VM. `DialGuest` connects to guest loopback TCP ports. `DialVsock` and `ListenVsock` provide vsock streams. Set `http.Client.Transport` to `vm.HTTPTransport()` to reach HTTP services inside the guest.
- `Snapshot` captures memory, device state, and disk generations at a kernel safe point. `Image.Encode` writes KWSNAP1 and `snapshot.Decode` reads it for `Config.Restore`. Keep the corresponding disk and its `.kwsnap` sidecar, or copy the complete directory-backed disk. Call `Sync` before closing the VM to flush guest changes to the persistent disk.
- `Config.Commands` registers Go callbacks as guest commands. `Config.WASI` enables WASI programs with file access mediated by guest permissions and file descriptors. `Config.SharedMemory` exposes guest `/dev/shm` objects to the host.
- `Config.Media` enables playback, microphone, and camera access. `SerialPorts`, `USB`, and `Bluetooth` connect to guest serial, USB, and HCI drivers. Physical devices depend on host OS and driver support.
- The optional `network/tailnet` Go module integrates the Tailscale userspace tunnel through `network.Config.Tunnel` and stores node state in a caller-supplied directory. Tests cover WireGuard between two nodes, MagicDNS, and exit nodes. [Tailnet integration tests](integration/tailnet)

## Graphics and media

Prepare the desktop assets using the [build guide](docs/build.md#desktop-build), then build and run the desktop command.

```sh
python3 tools/build.py build --profile desktop
bin="dist/bin/$(go env GOOS)-$(go env GOARCH)"
"$bin/unkernel-desktop" --assets-dir dist/assets
"$bin/unkernel-desktop" --assets-dir dist/assets --gl --video --disk alpine.raw
"$bin/unkernel-desktop" --assets-dir dist/assets --wayland -- /path/to/guest-app
```

`desktop.Run` presents the guest framebuffer in a host window and relays keyboard, mouse, and scroll input. `--wayland` opens native windows for guest Wayland toplevels. The desktop command installs the matching Vulkan ICD, Vulkan loader, VA driver, and wlandr into Alpine. Host graphics and media call system libraries dynamically. The desktop build uses the `nofakecgo` build tag with CGO disabled.

| Interface | Verified on macOS arm64 |
| --- | --- |
| DRM/KMS and virgl | Guest DRM clear and readback, native texture cropping, Wayland buffer conversion, and pixel-by-pixel verification of a GPU-rendered triangle. Use `/usr/bin/kw-gl` in Alpine for offscreen EGL/GLES programs. |
| Vulkan | Guest SPIR-V on Metal, including compute, descriptor writes and copies, dynamic offsets, push constants, vertex buffer draws, flat shading, and swapchain image readback. The render path supports single-sample 2D RGBA/BGRA color attachments. |
| Wayland | Shared memory surfaces, multiple native windows, and input forwarding. |
| ALSA | Guest FFmpeg sends 48 kHz stereo S16 PCM silence to `hw:0,0` for host playback. |
| VA-API | Byte-for-byte readback of all 6,144 H.264 Constrained Baseline samples, matching NV12 hashes for 32 H.264 Main/High frames decoded with Alpine FFmpeg 8.1.4, and multi-frame VP9 Profile 0 verification. |

For SDK use, set `Config.GL` for virgl, `Config.Wayland` for the compositor, or `Config.Video` for hardware decode. Call `desktop/vulkan.Listen(ctx, vm)` to start the Vulkan service and `desktop/alpine.Install(ctx, vm)` to install guest drivers. [Mesa build and usage](desktop/alpine/MESA.md) · [VA-API tests](desktop/alpine/testdata/README.md)

## Verification and performance

Run the Go test suite from a source checkout, and prepare the [guest assets and test fixtures](docs/build.md#tests) to include guest integration tests.

```sh
CGO_ENABLED=0 go test -tags nofakecgo ./...
(cd network/tailnet && CGO_ENABLED=0 go test ./...)
(cd integration/tailnet && CGO_ENABLED=0 go test ./...)
```

The benchmark uses the same kernel and Alpine image for Go and TypeScript, with one vCPU, 256 MiB of RAM, and Node.js 26.13.0. The table reports the median Go time divided by the median TypeScript time over five runs. Values below 1 favor Go. **The performance gate currently fails.** With `--check`, the benchmark exits nonzero when any Go measurement is slower.

```sh
node tools/perf/compare.mjs --assets-dir dist/assets --sdk /absolute/path/to/dist/node.mjs --rounds 5 --check
node tools/perf/compare.mjs --assets-dir dist/assets --sdk /absolute/path/to/dist/node.mjs --rounds 5 --io --check
```

| Host | Cold boot | Warm boot (CPU suite) | fork | sort | gzip | Write and sync 2 MiB | Read 2 MiB | HTTP 1 MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| macOS arm64 | 2.23 | 1.26 | 3.23 | 4.27 | 3.99 | 2.12 | 5.23 | 2.09 |
| Linux arm64 | 4.46 | 0.99 | 1.97 | 3.20 | 3.05 | 1.01 | 2.70 | 1.27 |

The raw data includes per-run timings, output digests, and JIT counts. [macOS CPU](tools/perf/results-darwin-arm64.json) · [macOS I/O](tools/perf/io-results-darwin-arm64.json) · [Linux CPU](tools/perf/results-linux-arm64.json) · [Linux I/O](tools/perf/io-results-linux-arm64.json)

On macOS, the sort profile was dominated by Wasm blocks generated by kwemu. The sequential read trace recorded 2,228,224 data-disk bytes and about 0.2 ms of host read time in each SDK. [CPU tuning](tools/perf/cpu-tuning-darwin-arm64.md) · [I/O trace](tools/perf/io-audit-darwin-arm64.json)

To prepare a cache for the current Go version, OS, architecture, and CPU features, run `unkernel-precompile --assets-dir PATH --cache DIR --boot` and launch with `--cache-dir DIR`. On macOS arm64, the first boot took 196 ms with the cache installed, or 248 ms including decompression and installation. The TypeScript run in the same group took 240 ms. [Precompile measurement](tools/perf/precompiled-darwin-arm64.json)

| Host | Verification |
| --- | --- |
| macOS arm64 | Alpine boot, disk, networking, desktop, GPU, video, and benchmarks |
| Linux arm64 | Alpine boot, sparse files, and benchmarks in a Virtualization.framework VM |
| macOS amd64 | Alpine boot under Rosetta on macOS arm64 |
| Linux amd64 | Alpine boot under Apple Linux Rosetta inside a Linux arm64 VM |
| Windows amd64 and arm64 | Cross-compiled with CGO disabled |

For musl-only Linux hosts, specify the musl ELF interpreter for the target architecture when linking. [Linux build and benchmark instructions](tools/perf/linux-arm64.md)

## License

The Go project uses the [MIT License](LICENSE). The guest kernel, root filesystem, graphics modules, and other third-party components retain their respective licenses. [Third-party sources and notices](docs/third-party.md)
