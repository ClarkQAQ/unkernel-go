# Build and package

Use Go 1.27.3 or later and Python 3.11 or later. Run the commands from the repository root. The build script uses CGO-disabled builds and writes output to `dist/`. Use `--dist PATH` on each invocation to use a different output directory.

## Wasm runtime

The root module and `integration/tailnet` resolve `github.com/tetratelabs/wazero` to [the local v1.12.0 fork](../pkg/wazero/UNKERNEL.md). Ordinary Go commands, the release builder and the precompiler use the same sources. Wazevo generates native code on supported ARM64 and amd64 hosts. The runtime keeps the upstream interpreter available on other targets.

```sh
CGO_ENABLED=0 go test -tags nofakecgo ./...
(cd pkg/wazero && CGO_ENABLED=0 go test -mod=readonly ./...)
CGO_ENABLED=0 go build -tags nofakecgo -o dist/perf ./tools/perf
python3 tools/test_wazero.py
```

The last command runs the upstream specification, engine, fuzz regression and file cache suites against a temporary copy of the fork. It uses the pinned Go module archive, downloading it on demand. Regular builds and unit tests use the checked-in sources and fixtures. The native cache is versioned separately from stock wazero. Regenerate precompiled caches after a compiler revision change.

Go only applies `replace` directives from the main module. A separate Go program importing unkernel can select this compiler with `go mod edit -replace=github.com/tetratelabs/wazero=/absolute/path/to/unkernel-go/pkg/wazero`.

### Compare runtimes

Use a temporary module file to build the same Go host against unmodified wazero. This keeps the checkout and its dependency lock file intact. Prepare the core assets first.

```sh
export CGO_ENABLED=0 GOWORK=off
work=$(mktemp -d)
cp go.mod "$work/upstream.mod"
cp go.sum "$work/upstream.sum"
go mod edit -modfile="$work/upstream.mod" -dropreplace=github.com/tetratelabs/wazero
go mod download -modfile="$work/upstream.mod" github.com/tetratelabs/wazero
go build -mod=readonly -modfile="$work/upstream.mod" -o "$work/upstream" ./tools/perf
go build -mod=readonly -o "$work/worker" ./tools/perf
node tools/perf/compare.mjs --baseline "$work/upstream" --worker "$work/worker" --rounds 15
```

For a TypeScript reference, point `--sdk` at `dist/node.mjs` from the matching npm package. The browser case runs labwc and Firefox inside the [window image](#window-build) and measures readiness, click and scroll events. Use the separate window tests below for the host compositor, pixel checks and the Dock.

```sh
npm pack unkernel@0.3.0-261208-e33fa0c --pack-destination "$work"
tar -xzf "$work/unkernel-0.3.0-261208-e33fa0c.tgz" -C "$work"
sdk="$work/package/dist/node.mjs"
node --test tools/perf/statistics.test.mjs
node tools/perf/compare.mjs --sdk "$sdk" --worker "$work/worker" --rounds 21 --target-speedup 1
node tools/perf/compare.mjs --sdk "$sdk" --worker "$work/worker" --rounds 11 --io
node tools/perf/compare.mjs --sdk "$sdk" --worker "$work/worker" --rounds 5 --firefox
```

The CPU gate uses the geometric mean of the four reference-to-Go median ratios. `--target-speedup 100` tests the 100× goal against a saved original Go worker. A missed target still prints the JSON report before exiting with status 1. `--check` compares each median separately, including boot time.

Run the commands on each target architecture with a matching Node executable. For an amd64 test under Rosetta, set `GOARCH=amd64` before building both workers and invoke an x86-64 Node binary. The JSON records host and worker architectures and whether the Go worker ran under Rosetta. [Measurements and limitations](../tools/perf/wazero/README.md)

## Core build

To build Mesa locally, install [Zig 0.15.2 and the Mesa build dependencies](../desktop/alpine/MESA.md#重建). To skip that build, replace the first command with `python3 tools/build.py assets --from-dir /path/to/assets`.

```sh
python3 tools/build.py assets
python3 tools/build.py build
bin="dist/bin/$(go env GOOS)-$(go env GOARCH)"
"$bin/unkernel" run --assets-dir dist/assets -- /bin/cat /etc/alpine-release
```

The core profile downloads the standard Linux kernel, its SMP variant, `virgl.wasm` and the Alpine root filesystem from the pinned upstream release and verifies their SHA-256 digests. `build` produces `unkernel` and `unkernel-precompile`. Together, `virgl.wasm` and the locally built `mesa-virgl.tar.gz` add about 4.3 MiB to the core assets. The CLI can still boot with older assets in 2D mode.

## Desktop build

The desktop profile adds the desktop executable, graphics modules, and Alpine driver archives. To import a previously prepared desktop bundle, pass `--from-dir /path/to/assets` with `assets --profile desktop`.

To rebuild the Alpine graphics archives, use the pinned unkernel checkout and Zig 0.15.2. Prepare the Mesa build dependencies listed in the [Mesa guide](../desktop/alpine/MESA.md).

```sh
git clone https://github.com/pithings/unkernel.git /path/to/unkernel
git -C /path/to/unkernel checkout e33fa0cd7c874eda0f3d586eb58832b14ccea7b1
python3 tools/build.py assets --profile desktop --upstream /path/to/unkernel --zig /path/to/zig-0.15.2
python3 tools/build.py build --profile desktop
bin="dist/bin/$(go env GOOS)-$(go env GOARCH)"
"$bin/unkernel-desktop" --assets-dir dist/assets
```

The driver builder also supports compiling the Vulkan and VA-API test programs. See the [VA-API guide](../desktop/alpine/testdata/README.md).

## Window build

To build the image from source, prepare the [Mesa build dependencies](../desktop/alpine/MESA.md#重建), including the host Expat headers and library. To reuse an image on another target, replace the first command with `python3 tools/build.py assets --profile window --from-dir /path/to/assets`. Importing the assets skips the cross-compiler and image build.

```sh
python3 tools/build.py assets --profile window --zig /path/to/zig-0.15.2
python3 tools/build.py build --profile window
bin="dist/bin/$(go env GOOS)-$(go env GOARCH)"
"$bin/unkernel-window" --assets-dir dist/assets --net off
"$bin/unkernel-window" --assets-dir dist/assets --renderer virgl
```

The builder compiles a temporary host CLI, boots the pinned Alpine guest and resolves the aarch64 packages in `tools/guest/window/packages` using Alpine 3.24 main and community. The host downloads the package indexes, APKs, wland relay and the Simplified Chinese language pack for the resolved Firefox version. It checks the language pack against Mozilla’s release SHA-256 list. Downloads are cached in `dist/.build/window`. Remove that cache to refresh the indexes. Use `--jobs` to change download concurrency. A temporary guest disk stages installation and Rime deployment before `mkfs.erofs` creates the read-only `window.erofs`.

The window profile includes both kernel variants, `wland.wasm`, `virgl.wasm`, `window.erofs` and the installed APK list in `window-packages.txt`. The builder caches a separate Wayland-enabled Mesa build in `dist/.build/window/mesa-wayland.tar.gz` and installs it inside the image. All renderers use a single resizable host window.

All commands support [the same GPU modes](../README.md#guest-gpu). The default `auto` uses native CGL on macOS, EGL/GLES on Linux or WGL on Windows. The guest must submit a labwc GLES2 frame before the accelerated window opens. Auto retries with 2D DRM and Pixman if GPU setup or the initial GPU frame fails. The retry uses the same disk options. Forced VirGL reports the error directly. The window image includes `drm_info` and `eglinfo` for checking DRM and Wayland rendering.

Firefox uses native Wayland. Left-click its Dock icon or select Firefox in the desktop menu to start it or focus an existing window. Middle-click the icon to open a new window. The foot server shares font and Wayland setup across terminals.

The window profile defaults to one vCPU. During testing of an earlier image on macOS arm64, a two-vCPU guest intermittently crashed the host when browser startup, Rime deployment and repeated process queries overlapped. The same workload passed five consecutive runs on one vCPU.

## Distribution archives

Prepare the assets for the selected profile, then package for the target host.

```sh
python3 tools/build.py package --profile core --goos linux --goarch arm64
python3 tools/build.py package --profile desktop --goos windows --goarch amd64
```

`package` builds the executables and writes an archive named `dist/unkernel-go-<profile>-<goos>-<goarch>.tar.gz`, or `.zip` for Windows. The top-level directory in the archive contains the executables, a sibling `assets/` directory, license notices, and a `SHA256SUMS` file for the extracted contents. Run the executable from that directory or give its path from another working directory. On Windows use the `.exe` suffix.

```sh
./unkernel run -- /bin/cat /etc/alpine-release
```

The commands accept `--assets-dir` to use another directory. To precompile for a release, run `unkernel-precompile --cache DIR --boot` on the target host, and pass `--cache-dir DIR` to the CLI. Use `--smp` to precompile the SMP kernel. Keep the applicable license notices and corresponding source available when distributing guest assets. [Third-party sources and notices](third-party.md)

## SDK asset inputs

Set `Config.Assets` to `assets.Directory(path)` to use a prepared asset directory. For assets from another source, fill the matching fields of an `assets.Bundle` with `assets.File(path)`, `assets.Bytes(data)`, or the result of `assets.FromReader(reader)`. The package import path is `unkernel/assets`.

| Bundle field | File name | Used by |
| --- | --- | --- |
| `Kernel` | `unkernel.wasm` | Default single-vCPU guest |
| `SMPKernel` | `unkernel-smp.wasm` | Guest with more than one vCPU |
| `Distro` | `alpine.erofs` | Alpine root filesystem |
| `Distro` | `window.erofs` | Preinstalled desktop, selected explicitly by `unkernel-window` |
| `Virgl` | `virgl.wasm` | Auto and forced VirGL, including legacy `Config.GL` |
| `Wayland` | `wland.wasm` | `Config.Wayland` |
| `Naga` | `kwvk-naga.wasm` | `desktop/vulkan.Listen` |
| `Drivers` | `drivers.tar.gz` | `desktop/alpine.Install` |
| `Mesa` | `mesa-virgl.tar.gz` | System EGL/GLES in core and desktop Alpine. The window image includes its own Wayland build |

`Config.Kernel` overrides the selected kernel. `Config.Distro` overrides the bundle's root filesystem and must be read-only. Provide the guest graphics libraries in custom disk images passed via `Config.Distro`. A custom kernel also needs the `unkernel.datadisk` Wasm section to initialize a new writable disk.

## Tests

The Go test suite can run from a source checkout without preparing any binary assets. Guest tests use `UNKERNEL_TEST_ASSETS_DIR`, and tests with separately built guest programs also use `UNKERNEL_TEST_FIXTURES_DIR`. These tests skip when their environment variables are unset. Set absolute paths so packages under different working directories use the same inputs.

```sh
python3 tools/build.py assets
export UNKERNEL_TEST_ASSETS_DIR="$PWD/dist/assets"
CGO_ENABLED=0 go test -tags nofakecgo ./...
(cd network/tailnet && CGO_ENABLED=0 go test ./...)
(cd integration/tailnet && CGO_ENABLED=0 go test ./...)

python3 tools/build.py fixtures --wat2wasm /path/to/wat2wasm
UNKERNEL_TEST_FIXTURES_DIR="$PWD/dist/fixtures" CGO_ENABLED=0 go test ./internal/guestwasi
```

The headless desktop test boots offline, resizes labwc and opens terminals from the Dock and the labwc menu. Enable the Firefox test to check Dock launch, middle-click for a second window and reopening from the desktop menu after closing both windows.

```sh
export UNKERNEL_TEST_ASSETS_DIR="$PWD/dist/assets"
UNKERNEL_TEST_WINDOW_FIREFOX=1 \
  CGO_ENABLED=0 go test -tags nofakecgo -count=1 -v ./cmd/unkernel-window
```

On a machine with hardware GL, set `UNKERNEL_GPU_HARDWARE=1` to verify automatic GPU selection, the first GPU frame, guest DRM and EGL discovery, and Firefox WebGL shader output. Set `UNKERNEL_TEST_RENDERER=virgl` to require hardware in every window test. Use `--renderers` to compare both modes with one binary and the same guest assets. The timed browser test uses a separate page from the WebGL test.

```sh
UNKERNEL_GPU_HARDWARE=1 UNKERNEL_TEST_WINDOW_FIREFOX=1 UNKERNEL_TEST_BROWSER=firefox \
  CGO_ENABLED=0 go test -tags nofakecgo -count=1 -v ./cmd/unkernel-window
CGO_ENABLED=0 go test -c -tags nofakecgo -o dist/window.test ./cmd/unkernel-window
python3 tools/perf/window.py --renderers --worker dist/window.test --rounds 5
```

To measure Firefox startup, run the following test. It checks a local JavaScript page, a mouse click and a scroll event by reading back the desktop pixels. Each run uses a new profile. Set `BENCH_CACHE` to separate compilation caches. To compare GNOME Web, add `epiphany epiphany-lang` to a benchmark copy of the window package list, rebuild the image and use `UNKERNEL_TEST_BROWSER=epiphany`. [Measurement details](../tools/perf/wazero/README.md)

```sh
UNKERNEL_TEST_ASSETS_DIR="$PWD/dist/assets" UNKERNEL_TEST_BROWSER=firefox \
  CGO_ENABLED=0 go test -tags nofakecgo -count=1 -run '^TestWindowBrowser$' -v ./cmd/unkernel-window
```

Save a window test binary before changing the runtime. Build the second binary from the new checkout and run both with the same assets. Round zero records an empty-cache launch. Each application and binary gets a separate compilation cache. The remaining rounds alternate execution order and use fresh temporary guest profiles. The report includes raw timings in milliseconds and, on macOS, peak resident memory in MiB.

```sh
CGO_ENABLED=0 go test -c -tags nofakecgo -o dist/window-before.test ./cmd/unkernel-window
# After changing the runtime
CGO_ENABLED=0 go test -c -tags nofakecgo -o dist/window-after.test ./cmd/unkernel-window
python3 tools/perf/window.py --baseline dist/window-before.test --worker dist/window-after.test --rounds 5
```

Prepare desktop assets first for the Wayland test. Build the desktop fixtures using a [wland checkout](https://github.com/pithings/wland/tree/e72f4c9c7577b7549a80096d028f5d255aa86df0) and Zig 0.16.0. The GLES fixture uses Zig 0.15.2 and the Mesa build dependencies when it has not already been built with the desktop assets. You can also import prepared fixtures with `fixtures --profile desktop --from-dir /path/to/fixtures`.

```sh
git clone https://github.com/pithings/wland.git /path/to/wland
git -C /path/to/wland checkout e72f4c9c7577b7549a80096d028f5d255aa86df0
python3 tools/build.py fixtures --profile desktop --wland /path/to/wland \
  --wat2wasm /path/to/wat2wasm --zig16 /path/to/zig-0.16.0 --zig /path/to/zig-0.15.2
export UNKERNEL_TEST_ASSETS_DIR="$PWD/dist/assets"
export UNKERNEL_TEST_FIXTURES_DIR="$PWD/dist/fixtures"
CGO_ENABLED=0 go test -tags nofakecgo ./...
```

Set `UNKERNEL_GPU_HARDWARE=1` for hardware-dependent GPU cases on a host with a compatible driver. See the [Mesa guide](../desktop/alpine/MESA.md) and [VA-API test instructions](../desktop/alpine/testdata/README.md) for guest-specific setup.

For TypeScript compatibility checks, use the matching unkernel checkout and Node SDK.

```sh
UNKERNEL_TS_SOURCE=/absolute/path/to/unkernel CGO_ENABLED=0 go test -run TestDirectoryTypeScript ./storage/disk
UNKERNEL_TS_SDK=/absolute/path/to/dist/node.mjs CGO_ENABLED=0 go test -run TestTypeScriptSnapshot .
```
