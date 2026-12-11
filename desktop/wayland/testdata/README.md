The arm64 Linux client in `dist/fixtures/wland-fixture.gz` is built from the upstream wland fixture sources. It uses the same revision as the compositor. Both use the Mozilla Public License 2.0. [Pinned wland fixture source](https://github.com/pithings/wland/tree/e72f4c9c7577b7549a80096d028f5d255aa86df0/test/fixture) · [wland license](../../../docs/licenses/WLAND-LICENSE)

Run the fixture builder from this repository with the pinned wland checkout and Zig 0.16.0. For the remaining desktop fixture prerequisites, see the [desktop test asset setup](../../../docs/build.md#tests).

```sh
python3 tools/build.py fixtures --profile desktop \
  --wland /path/to/wland --zig16 /path/to/zig-0.16.0
```
