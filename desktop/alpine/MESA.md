# Alpine 客体的 EGL 与 OpenGL ES

在 SDK 中提供桌面资产并启用 `GL`，再调用 `alpine.Install(ctx, vm)`。安装器从资产目录的 `mesa-virgl.tar.gz` 将 aarch64-musl 图形库写入 `/usr/lib/kw/virgl`，在 `/usr/bin` 安装 `kw-gl`。客体可以离线安装。命令行可执行程序需使用 Linux aarch64 的 musl ABI。[资产准备](../../docs/build.md#desktop-build)

```go
vm, err := unkernel.Open(ctx, unkernel.Config{
    Assets: assets.Directory("/absolute/path/to/assets"),
    GL:     true,
})
if err != nil {
    return err
}
defer vm.Close()
if err := alpine.Install(ctx, vm); err != nil {
    return err
}
result, err := vm.Exec(ctx, unkernel.Command{
    Path: "/usr/bin/kw-gl",
    Args: []string{"/path/to/my-gles-app"},
}, nil)
```

`kw-gl` 将 EGL、GLESv2、GBM、libdrm 和 zlib 私有库加入该进程的 `LD_LIBRARY_PATH`。它选择 Mesa 的 virpipe，默认使用 EGL surfaceless 平台。Mesa 通过客体的 `/tmp/.virgl_test`、kwbox 和 vsock 1019 将 GL 命令发送给宿主 virglrenderer。适用范围为离屏 OpenGL ES 2.0/3.0，包括 pbuffer、shader、纹理及读回。Wayland 和 X11 的 EGL 窗口平台未编入这个精简的 Mesa 客户端。

宿主使用 macOS CGL、Linux EGL/GLES 或 Windows WGL。macOS 和 Windows 需要可建立 OpenGL 4.1 或更高版本上下文的驱动，Linux 需要 EGL、GLES 3 和可用的渲染设备。客体的 `glGetString(GL_RENDERER)` 返回实际 renderer 名称。

## 验证

硬件回归在全新的 Alpine 中安装资产目录中的归档，执行 `/usr/bin/kw-gl` 下的 GLES2 程序。程序编译顶点和片元着色器，绘制覆盖 4 × 4 帧缓冲的三角形，并校验读回的全部像素。

```sh
UNKERNEL_TEST_ASSETS_DIR="$PWD/dist/assets" UNKERNEL_TEST_FIXTURES_DIR="$PWD/dist/fixtures" \
  CGO_ENABLED=0 UNKERNEL_GPU_HARDWARE=1 go test -count=1 -v ./desktop/alpine -run '^TestAlpineMesa$'
```

## 重建

构建机需提供 Python 3.11 或更新版本、Zig 0.15.2、pkg-config、Flex、tar、宿主 C/C++ 编译器。构建脚本校验 Mesa、Alpine APK、libdrm 与 zlib 源码归档的 SHA-256。以下命令在 macOS arm64 已完整复建并运行。

```sh
python3 -m venv /tmp/kw-mesa-tools
. /tmp/kw-mesa-tools/bin/activate
pip install 'meson==1.12.1' 'ninja==1.13.2' 'Mako==1.4.3' 'MarkupSafe==3.0.4' 'packaging==26.4' 'PyYAML==6.0.4' 'bison-bin==3.8.2.3'
python tools/guest/build_mesa.py /tmp/kw-mesa-build --zig /path/to/zig -j8 \
  --output dist/assets/mesa-virgl.tar.gz --fixture dist/fixtures/gles-check.gz
```

脚本生成 `dist/assets/mesa-virgl.tar.gz` 和仅供测试的 `dist/fixtures/gles-check.gz`。Mesa 26.1.6 的目标为 `aarch64-linux-musl`，启用 Gallium virgl、GBM、EGL、GLES2 和 OpenGL 核心，关闭 LLVM、Vulkan、GLX、EGL 窗口平台与 VA 前端。链接时写入 GNU build ID 供 Mesa 着色器缓存使用。完整的 Meson 参数记录在 [build_mesa.py](../../tools/guest/build_mesa.py)。

## 源码与许可

归档按上游组件分别分发许可文件与版权声明，在客体中可从 `/usr/share/licenses/unkernel-virgl` 查阅。Mesa 核心使用 MIT 许可，其组件保留各自许可。libdrm 取自 Alpine 3.24 的 2.4.134-r0，zlib 取自 1.4-r0，其余宿主 SDK 依赖由 Go Modules 管理。[Mesa 26.1.6 源码](https://archive.mesa3d.org/mesa-26.1.6.tar.xz)、[libdrm 2.4.134 源码](https://dri.freedesktop.org/libdrm/libdrm-2.4.134.tar.xz)、[zlib 1.4 源码](https://zlib.net/fossils/zlib-1.4.tar.gz)、[宿主 virglrenderer 的来源与许可](../../docs/licenses/VIRGL-NOTICE.md)
