# Build and package

Use Go 1.27.3 or later and Python 3.11 or later. Run the commands from the repository root. The build script uses CGO-disabled builds and writes output to `dist/`. Use `--dist PATH` on each invocation to use a different output directory.

## Core build

```sh
python3 tools/build.py assets
python3 tools/build.py build
bin="dist/bin/$(go env GOOS)-$(go env GOARCH)"
"$bin/unkernel" run --assets-dir dist/assets -- /bin/cat /etc/alpine-release
```

The core profile downloads the standard Linux kernel, its SMP variant, and the Alpine root filesystem from the pinned upstream release and verifies their SHA-256 digests. `build` produces `unkernel` and `unkernel-precompile`. If you already have a matching asset directory, import it with `python3 tools/build.py assets --from-dir /path/to/assets`.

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

All three commands accept `--assets-dir` to use another directory. To precompile for a release, run `unkernel-precompile --cache DIR --boot` on the target host, and pass `--cache-dir DIR` to the CLI. Use `--smp` to precompile the SMP kernel. Keep the applicable license notices and corresponding source available when distributing guest assets. [Third-party sources and notices](third-party.md)

## SDK asset inputs

Set `Config.Assets` to `assets.Directory(path)` to use a prepared asset directory. For assets from another source, fill the matching fields of an `assets.Bundle` with `assets.File(path)`, `assets.Bytes(data)`, or the result of `assets.FromReader(reader)`. The package import path is `unkernel/assets`.

| Bundle field | File name | Used by |
| --- | --- | --- |
| `Kernel` | `unkernel.wasm` | Default single-vCPU guest |
| `SMPKernel` | `unkernel-smp.wasm` | Guest with more than one vCPU |
| `Distro` | `alpine.erofs` | Alpine root filesystem |
| `Virgl` | `virgl.wasm` | `Config.GL` |
| `Wayland` | `wland.wasm` | `Config.Wayland` |
| `Naga` | `kwvk-naga.wasm` | `desktop/vulkan.Listen` |
| `Drivers` | `drivers.tar.gz` | `desktop/alpine.Install` |
| `Mesa` | `mesa-virgl.tar.gz` | `desktop/alpine.Install` with virgl enabled |

`Config.Kernel` overrides the selected kernel. `Config.Distro` overrides the bundle's root filesystem and must be read-only. A custom kernel also needs the `unkernel.datadisk` Wasm section to initialize a new writable disk.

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
