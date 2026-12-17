# Linux arm64 实测

本页保留原始版本的测量环境与数据。[内置 wazero 分支实测](wazero/README.md) 记录新版的对照结果。

外层系统是 Apple M5 Pro 上由 Virtualization.framework 启动的 Alpine 3.25.0，使用 Linux 7.3.7-1-virt、3 个 vCPU、4 GiB RAM。基准采用 Go 1.27.3、Node.js v26.13.0 官方 linux-arm64 发行包和 glibc 2.41。内层是同一个 unkernel 内核与 Alpine 3.24.4 镜像，分配 1 个 vCPU、256 MiB RAM。每套基准交替运行 5 轮，逐项核对 guest 命令输出。

在 Linux arm64 上，从本仓库目录执行以下命令即可复现。宿主需要 Go 1.27.3、Python 3.11、Node.js v26.13.0 及 npm。只有准备依赖时需要联网。

```sh
baseline=$(mktemp -d)
python3 tools/build.py assets
npm pack unkernel@0.3.0-261208-e33fa0c --pack-destination "$baseline"
tar -xzf "$baseline"/unkernel-*.tgz -C "$baseline"
CGO_ENABLED=0 go build -o "$baseline/worker" ./tools/perf
node tools/perf/compare.mjs --assets-dir dist/assets --sdk "$baseline/package/dist/node.mjs" \
  --worker "$baseline/worker" --rounds 5 > results-linux-arm64.json
node tools/perf/compare.mjs --assets-dir dist/assets --sdk "$baseline/package/dist/node.mjs" \
  --worker "$baseline/worker" --rounds 5 --io > io-results-linux-arm64.json
```

JSON 的 `medians.*.ratio` 为 Go 耗时除以 Node 耗时，小于 1 表示 Go 更快。CPU 套件的冷启动比为 4.46，热启动比为 0.99，fork、sort、gzip、apk 分别为 1.97、3.20、3.05、1.82。I/O 套件的 2 MiB 写入比为 1.01、读取为 2.70，1 MiB HTTP 响应为 1.27。原始数据含每轮毫秒数和 JIT 计数。[CPU 结果](results-linux-arm64.json) · [I/O 结果](io-results-linux-arm64.json)

## Alpine musl 宿主与磁盘

以下生成以 Alpine 原生 musl 作为 ELF 解释器的发行件。已在仅有 musl 的 Linux arm64 宿主成功启动内层 Alpine。这个构建可以避免默认 linux-arm64 产物对 `/lib/ld-linux-aarch64.so.1` 路径的依赖。

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build \
  -ldflags '-I /lib/ld-musl-aarch64.so.1' -o dist/unkernel-musl ./cmd/unkernel
./dist/unkernel-musl run --assets-dir dist/assets -net off -memory 128 -- /bin/cat /etc/alpine-release
```

在同一外层 Alpine 上，默认解释器指向 musl 的兼容符号链接也通过了 CLI 启动与两次打开同一稀疏 ext4 镜像的验证。首个进程写入 `/etc/acceptance`，重开后读到了原值。逻辑容量为 4.0 GiB，文件实际分配 2.3 MiB。

```sh
./dist/unkernel-musl run --assets-dir dist/assets -net off -disk dist/disk.img -user root -- /bin/sh -ec 'echo survives-reopen > /etc/acceptance'
./dist/unkernel-musl run --assets-dir dist/assets -net off -disk dist/disk.img -- /bin/cat /etc/acceptance
du -h dist/disk.img
```

额外的 linux-amd64 发行件在同一台 Linux arm64 虚拟机内使用 Apple Linux Rosetta 执行，成功启动了内层 Alpine 3.24.4 并读取到 Linux 7.3.8+。上述性能样本全部来自原生 arm64 进程。
