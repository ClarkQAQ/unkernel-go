# VA-API 端到端验收

在项目根目录执行。先准备桌面资产并设置 `UNKERNEL_TEST_ASSETS_DIR`。把 `UPSTREAM` 指向 unkernel 的 `e33fa0cd7c874eda0f3d586eb58832b14ccea7b1` 检出，把 `VA_HEADERS` 指向含有 `va/va.h` 和 `va/va_version.h` 的 libva 2.22 头文件目录。交叉编译器使用 Zig 0.15.2。[桌面资产准备](../../../docs/build.md#desktop-build) · [驱动与测试程序构建脚本](../../../tools/guest/build_drivers.py)

```sh
export UNKERNEL_TEST_ASSETS_DIR="$PWD/dist/assets"
```

驱动脚本的 `--fixtures` 参数可以直接生成 `h264-readback`、`va-decode` 与 Vulkan 测试程序。

```sh
python3 tools/guest/build_drivers.py "$UPSTREAM" --zig /path/to/zig-0.15.2 \
  --output dist/assets/drivers.tar.gz --fixtures dist/fixtures
```

H.264 Constrained Baseline 测试通过真实 Guest 驱动读取 64×64 NV12 图像，校验全部 6144 个采样。

```sh
work=$(mktemp -d)
zig cc -target aarch64-linux-musl -mcpu=generic -dynamic -O2 -I"$VA_HEADERS" \
  desktop/alpine/testdata/video.c -o "$work/h264"
CGO_ENABLED=0 UNKERNEL_VA_FIXTURE="$work/h264" \
  go test -count=1 -run '^TestGuestNativeVA$' ./desktop/alpine
```

在支持 VP9 硬解的 macOS 上，以下命令使用上游 `va-decode.c` 对照 libvpx 官方的 I420 帧摘要。三个测试向量共 34 帧。

```sh
zig cc -target aarch64-linux-musl -mcpu=generic -dynamic -D_GNU_SOURCE -O2 \
  -I"$VA_HEADERS" "$UPSTREAM/va/test/va-decode.c" -o "$work/va-decode"
base=https://storage.googleapis.com/downloads.webmproject.org/test_data/libvpx
for name in vp90-2-08-tile-4x4 vp90-2-10-show-existing-frame vp90-2-10-show-existing-frame2; do
  curl -fsSL "$base/$name.webm" -o "$work/$name.webm"
  curl -fsSL "$base/$name.webm.md5" -o "$work/$name.md5"
  node "$UPSTREAM/test/va/webm-ivf.mjs" "$work/$name.webm" "$work/$name.ivf"
  CGO_ENABLED=0 UNKERNEL_VP9_FIXTURE="$work/va-decode" \
    UNKERNEL_VP9_IVF="$work/$name.ivf" UNKERNEL_VP9_MD5="$work/$name.md5" \
    go test -count=1 -run '^TestGuestVP9$' ./desktop/alpine || exit 1
done
```

H.264 Main 和 High 通过 Alpine 的 FFmpeg VA-API 硬件路径验证。测试会检查过滤器收到 VA 表面，并将每帧下载出的 NV12 与独立的软件解码对比。以下样例用非宏块对齐的尺寸、B 帧、三个参考帧和 JVT 量化矩阵测试 High Profile。宿主 FFmpeg 需要支持 libx264。

```sh
CGO_ENABLED=0 go run ./cmd/unkernel run --assets-dir dist/assets --user root --memory 768 --disk "$work/data.ext4" -- \
  /sbin/apk --repository https://dl-cdn.alpinelinux.org/alpine/v3.24/community add ffmpeg libva-utils
ffmpeg -v error -f lavfi -i testsrc2=size=126x94:rate=12 -frames:v 8 \
  -pix_fmt yuv420p -c:v libx264 -profile:v high \
  -x264-params 'ref=3:bframes=2:threads=1:keyint=30:cqm=jvt' -f h264 "$work/high.h264"
ffmpeg -v error -i "$work/high.h264" -pix_fmt nv12 -f framemd5 "$work/high.md5"
CGO_ENABLED=0 UNKERNEL_VA_DISK="$work/data.ext4" UNKERNEL_VA_CLIP="$work/high.h264" \
  UNKERNEL_VA_MD5="$work/high.md5" go test -count=1 -run '^TestGuestFFmpegVA$' ./desktop/alpine
```
