# wazero in unkernel

This directory is a source fork of [wazero v1.12.0](https://github.com/tetratelabs/wazero/tree/v1.12.0) under the upstream [license](LICENSE) and [notice](NOTICE). It keeps the original module path, unit tests, examples and their fixtures. The Go module checksum is `h1:DuWcpNu/FzgEXgGBDp8J1Spc+CWOvvtvVyjKlaZopYU=`.

## Local changes

* With multiple compilation workers, large modules hash their bytes during decoding and validation. Independent batches of function bodies validate in parallel. Errors are reported in source order. Compilation schedules large functions early and assembles them in source order. The host can read the original SHA-256 from the compiled module to identify its kernel.
* Wazevo folds repeated integer expressions, reuses dominating bounds checks and recognizes dense switches on bytes. In simple dispatch loops a known next state can jump directly to a forward case. Back edges retain the dispatcher. Functions with termination checks keep those checks on every loop iteration.
* Both backends share cold memory traps when the context register matches and no source location is required. Mask tests respect operand order and the flags needed by signed and unsigned comparisons. ARM64 can combine guest flag computations, bit-field extraction and paired loads. amd64 uses scaled addressing, avoids redundant extensions and reuses comparisons for conditional moves.
* Concurrent compilers coordinate by module ID. Indirect single-function modules defer Go entry code until a host requests it. Single-function compilation reuses scratch storage. Cache hits and new builds publish fully initialized modules. Large cache writes stream native code directly from the executable mapping. Buffered reads group the function offsets and handle short reads.
* The concrete module instance supports a scoped table binding for single-function modules. The unkernel host uses it only with a known single-vCPU emitter. A binding keeps its function alive until the host restores the slot. Other importers retain normal wazero table lifetime rules.
* The compiler version in [internal/version/version.go](internal/version/version.go) isolates the native cache. Bump it whenever code generation, layout or serialization changes. The file cache publishes replaceable native artifacts by atomic rename.
* The decoder accepts an empty DWARF abbreviation table for debug records without abbreviation data, including the upstream listener test fixture on Go 1.27.

The [kernel host](../../internal/kernel/jit.go) recognizes the pinned single-vCPU emitter by its kernel digest. It can normalize block descriptors, keep guest registers in their dedicated register file, and restore a previous table entry when its slot is freed. Other kernels use the general binding path. Every generated module goes through Wasm validation. The host also builds with upstream v1.12.0 through the standard Wasm import and export APIs.

## Testing and updates

From the repository root, run the following commands.

```sh
(cd pkg/wazero && CGO_ENABLED=0 go test -mod=readonly -count=1 ./...)
CGO_ENABLED=0 go test -count=1 ./internal/kernel
python3 tools/test_wazero.py
```

[The suite runner](../../tools/test_wazero.py) verifies the pinned archive and overlays its integration suites onto a temporary copy of this directory. The only checked-in integration fixture is the small Wasm file embedded by the context cancellation example. Upstream site, release tooling and bulk integration data are omitted.

For an upgrade, compare with the directory reported by `go mod download -json github.com/tetratelabs/wazero@v1.12.0` outside the checkout. Reconcile the local changes with upstream, update both consuming modules and the version and checksum in the suite runner, bump the native cache revision, and rerun the tests on both architectures. See [build and benchmark commands](../../docs/build.md).
