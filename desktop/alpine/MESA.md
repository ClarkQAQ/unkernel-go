# Alpine 客体的 EGL 与 OpenGL ES

标准 Alpine 启动时会探测宿主 GL。Linux 的 `virtio_gpu` 驱动提供 `/dev/dri/card0`、`/dev/dri/renderD128` 和 `/sys/class/drm`，普通用户可以直接运行 aarch64-musl 的 EGL/GLES 程序。设备挂在 `kwvirtio` 平台总线上，`lspci` 无法列出它。可用 `cat /sys/class/drm/card0-Virtual-1/status` 查看连接状态。

`unkernel shell`、`unkernel run`、两个桌面程序和 SDK 共用[四种渲染模式](../../README.md#guest-gpu)。默认的 `auto` 在硬件探测或 Mesa 初始化失败后重试 2D。指定 `virgl` 可以要求硬件渲染并直接获取失败原因。

```go
vm, err := unkernel.Open(ctx, unkernel.Config{
    Assets:  assets.Directory("/absolute/path/to/assets"),
    GPUMode: unkernel.GPUVirgl,
})
if err != nil {
    return err
}
defer vm.Close()
result, err := vm.Exec(ctx, unkernel.Command{
    Path: "/path/to/my-gles-app",
    User: "user",
}, nil)
```

### 系统驱动

[核心镜像](../../docs/build.md#core-build)和普通桌面镜像使用离屏版 Mesa，支持 EGL surfaceless、GBM、OpenGL ES 2.0/3.0。宿主将 `mesa-virgl.tar.gz` 解压后流式传入客体，在 `/run/kw-gpu` 内展开。musl 搜索路径通过临时绑定挂载生效，保留原有路径。若原系统缺少 `/etc/ld-musl-aarch64.path`，首次启动会创建只含 musl 标准路径的文件作为挂载点。驱动文件和新增的 GPU 路径随关机清除。通过 `Config.Distro` 提供自定义根盘时，需要在镜像中准备用户态驱动。

旧接口 `Config.GL` 仍会启动 vtest 桥。配合 `alpine.Install(ctx, vm)`，可以继续使用 `/usr/bin/kw-gl` 通过 `/tmp/.virgl_test` 和 vsock 1019 执行 virpipe 程序。常规应用直接使用 DRM 渲染节点，无需包装命令或设置库路径。

宿主使用 macOS CGL、Linux EGL/GLES 或 Windows WGL。macOS 和 Windows 需要可建立 OpenGL 4.1 或更高版本上下文的驱动，Linux 需要 EGL、GLES 3 和可用的渲染设备。客体的 `glGetString(GL_RENDERER)` 返回实际 renderer 名称。

## 单窗口桌面

[`window` 镜像](../../docs/build.md#window-build)单独编译启用 Wayland EGL 的 Mesa，预装到 `/usr/lib/kw/virgl`。硬件模式下，labwc 使用 GLES2，Firefox 通过同一套 EGL 和 GBM 库使用 WebRender 和 WebGL。可以在 Firefox 的 `about:support` 中检查合成器与 WebGL 渲染器，在终端中执行以下命令。

```sh
ls -l /dev/dri
drm_info /dev/dri/card0
eglinfo -B
```

`drm_info` 应显示 `Driver: virtio_gpu` 和 `Status: connected`。Alpine 的 drm_info 2.9.0 查询编号为 0 的空属性时可能输出 `drmModeGetPropertyBlob: No such file or directory`，实测退出码为 0，EDID 读取成功。核对 `eglinfo` 的 Wayland 段，硬件渲染时应显示 `virgl (宿主显卡名)`。仅凭设备节点无法区分 2D 和硬件 3D。

宿主在确认 Wayland 提交前读回受损区域，复用每个表面的 RGBA 缓冲区。首次提交、尺寸变化及读取失败后的下一帧需要全量刷新。macOS 上 VirGL 使用 CGL，外层窗口用 Metal 显示，画面仍需在两者之间传输。该路径不提供视频硬解。

## 验证

以下回归覆盖普通用户在清空进程环境后绘制 4 × 4 三角形并逐像素读回、快照恢复、持久盘切换、原生 DRM 提交及旧版 `kw-gl`。准备好 desktop 和 window 两套资产及 GLES 测试程序后执行。

```sh
export UNKERNEL_TEST_ASSETS_DIR="$PWD/dist/assets" UNKERNEL_TEST_FIXTURES_DIR="$PWD/dist/fixtures"
export CGO_ENABLED=0 UNKERNEL_GPU_HARDWARE=1
go test -tags nofakecgo -count=1 -v . ./desktop/alpine ./desktop/virtgpu \
  -run '^Test(GuestSystemMesa|GuestGPUModes|MissingMesa|MesaDiskSwitch|AlpineMesa|AlpineVirgl|AlpineKMS)$'
go test -tags nofakecgo -count=1 -v ./cmd/unkernel-window -run '^TestWindow(GPU|Desktop|WebGL)$'
```

## 重建

构建机需提供 Python 3.11 或更新版本、Zig 0.15.2、pkg-config、Flex、tar、宿主 C/C++ 编译器。构建脚本校验 Mesa、Alpine APK、libdrm 与 zlib 源码归档的 SHA-256。`--wayland` 还需要宿主 Expat 头文件和库，用于编译与客体版本一致的 Wayland 1.25.0 扫描器。两个配置使用独立的构建目录。

```sh
python3 -m venv /tmp/kw-mesa-tools
. /tmp/kw-mesa-tools/bin/activate
pip install 'meson==1.12.1' 'ninja==1.13.0' 'Mako==1.3.10' 'MarkupSafe==3.0.3' 'packaging==26.0' 'PyYAML==6.0.3' 'bison-bin==3.8.2.3'
python tools/guest/build_mesa.py /tmp/kw-mesa-build --zig /path/to/zig -j8 \
  --output dist/assets/mesa-virgl.tar.gz --fixture dist/fixtures/gles-check.gz
python tools/guest/build_mesa.py /tmp/kw-mesa-wayland --zig /path/to/zig -j8 \
  --wayland --output dist/.build/window/mesa-wayland.tar.gz
```

第一条构建命令生成 SDK 的离屏驱动和测试程序。第二条生成单窗口桌面驱动，`assets --profile window` 会在缓存缺失或脚本更新时调用此步骤。Mesa 26.1.6 的目标为 `aarch64-linux-musl`，启用 Gallium virgl、GBM、EGL、GLES2 和 OpenGL 核心，关闭 LLVM、Vulkan、GLX 与 VA 前端。链接时写入 GNU build ID 供 Mesa 着色器缓存使用。完整的 Meson 参数记录在 [build_mesa.py](../../tools/guest/build_mesa.py)。

## 源码与许可

归档按上游组件分别分发许可文件与版权声明，核心镜像可在 `/run/kw-gpu/usr/share/licenses/unkernel-virgl` 查阅，单窗口桌面可在 `/usr/share/licenses/unkernel-virgl` 查阅。Mesa 核心使用 MIT 许可，其组件保留各自许可。libdrm 取自 Alpine 3.24 的 2.4.134-r0，zlib 取自 1.4-r0，其余宿主 SDK 依赖由 Go Modules 管理。[Mesa 26.1.6 源码](https://archive.mesa3d.org/mesa-26.1.6.tar.xz)、[libdrm 2.4.134 源码](https://dri.freedesktop.org/libdrm/libdrm-2.4.134.tar.xz)、[zlib 1.4 源码](https://zlib.net/fossils/zlib-1.4.tar.gz)、[宿主 virglrenderer 的来源与许可](../../docs/licenses/VIRGL-NOTICE.md)
