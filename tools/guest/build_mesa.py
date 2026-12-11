"""Build the optional Alpine virgl client libraries and the guest GLES fixture."""
import argparse
import gzip
import hashlib
import io
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.request

ALPINE_SOURCE = Path(__file__).resolve().parents[2] / "desktop/alpine"
MESA = "26.1.6"
ALPINE = "https://dl-cdn.alpinelinux.org/alpine/v3.24/main/aarch64"
APKS = {
    "libdrm": ("2.4.134-r0", "ad796caa2b8685d8a3d586bc06bb3b710efb497e8503372ac65c93ab7260623b"),
    "libdrm-dev": ("2.4.134-r0", "3e34b0a275c7b42f3b5b2887ca8fb1c656294ed40b01165a9735af9c7bf138e2"),
    "linux-headers": ("7.0.0-r1", "d61656e81116040ebac0bc8d9046a3ba97f01a00ee085809103576e8a437468f"),
    "zlib": ("1.4-r0", "d3e30d012a3445222b0b4a28f1d4d97ce67387f8b48561921111696da174f0de"),
    "zlib-dev": ("1.4-r0", "a74c9e3ca4e52700066c6cfee6a965dc1bc2e5e7896f987625afd9fdb121ada3"),
}
MESON_ARGS = [
    "-Dgallium-drivers=virgl", "-Dvulkan-drivers=", "-Dplatforms=", "-Dglx=disabled",
    "-Degl=enabled", "-Dgbm=enabled", "-Dgles1=disabled", "-Dgles2=enabled", "-Dopengl=true",
    "-Dllvm=disabled", "-Dshared-llvm=disabled", "-Dexpat=disabled", "-Dxmlconfig=disabled",
    "-Dgallium-va=disabled", "-Dvalgrind=disabled", "-Dzstd=disabled", "-Dbuild-tests=false",
    "-Dgallium-rusticl=false",
]

def fetch(work, name, url, digest):
    path = work / name
    if path.is_file():
        with path.open("rb") as f:
            if hashlib.file_digest(f, "sha256").hexdigest() == digest:
                return path
    with tempfile.TemporaryDirectory(dir=work) as tmp:
        stage = Path(tmp) / name
        urllib.request.urlretrieve(url, stage)
        with stage.open("rb") as f:
            if hashlib.file_digest(f, "sha256").hexdigest() != digest:
                raise ValueError(f"SHA-256 mismatch: {url}")
        stage.replace(path)
    return path

def extract(archive, dest):
    dest.mkdir(parents=True, exist_ok=True)
    flags = ["--ignore-zeros"] if archive.suffix == ".apk" else []
    subprocess.run(["tar", *flags, "-xf", archive, "-C", dest], check=True)

def build(work, zig, jobs, fixture_output):
    src, out, install, sysroot = work / f"mesa-{MESA}", work / "build", work / "install", work / "sys"
    archive = fetch(work, "mesa.tar.xz", f"https://archive.mesa3d.org/mesa-{MESA}.tar.xz",
                    "5296b88a0f1e012e2cb9ada150a2bbadf728ca81e5a4fb2ab43c83a4d2158606")
    if not src.is_dir():
        with tempfile.TemporaryDirectory(dir=work) as tmp:
            source_stage = Path(tmp)
            extract(archive, source_stage)
            (source_stage / src.name).replace(src)
    for pkg, (version, digest) in APKS.items():
        extract(fetch(work, pkg + ".apk", f"{ALPINE}/{pkg}-{version}.apk", digest), sysroot)
    # Zig 0.15.2 requires a single --version-script argument and ordinary archives.
    wrapper = work / "zig-wrapper.py"
    wrapper.write_text("""import os,sys
zig,tool,*args=sys.argv[1:]
if tool=="ar":
    args=[a.replace("csrDT","csrD") for a in args]
elif "-Wl,--version-script" in args:
    i=args.index("-Wl,--version-script")
    args[i:i+2]=["-Wl,--version-script="+args[i+1]]
os.execv(zig,[zig,tool,*args])
""")
    target = ["-target", "aarch64-linux-musl", "-fno-sanitize=all", "-D_GNU_SOURCE", f"-ffile-prefix-map={work}=/build"]
    cc = [sys.executable, str(wrapper), zig]
    config = work / "cross.ini"
    config.write_text(
        "[binaries]\n"
        + "\n".join(f"{key} = {cc + [tool] + opts!r}" for key, tool, opts in
                    [("c","cc",target),("cpp","c++",target),("ar","ar",[])])
        + f"\npkg-config = {shutil.which('pkg-config')!r}\n"
        + f"[properties]\nneeds_exe_wrapper = true\nsys_root = '{sysroot}'\n"
        + f"pkg_config_libdir = '{sysroot}/usr/lib/pkgconfig'\n"
        + "[built-in options]\nc_link_args = ['-s','-Wl,--build-id=sha1']\ncpp_link_args = ['-s','-Wl,--build-id=sha1']\n"
        + "[host_machine]\ncpu_family = 'aarch64'\ncpu = 'aarch64'\nsystem = 'linux'\nendian = 'little'\n"
    )
    env = {**os.environ, "SOURCE_DATE_EPOCH": "0"}
    setup = ["meson", "setup"]
    if (out / "meson-private/coredata.dat").is_file():
        setup.append("--reconfigure")
    subprocess.run([*setup,out,src,"--cross-file",config,"--prefix=/usr","--libdir=lib",
                    "--buildtype=release",*MESON_ARGS], env=env, check=True)
    subprocess.run(["ninja","-C",out,f"-j{jobs}"], env=env, check=True)
    subprocess.run(["meson","install","-C",out,"--destdir",install], env=env, check=True)
    if fixture_output:
        fixture = work / "gles-check"
        subprocess.run([zig,"cc",*target,"-s","-O2","-dynamic","-I"+str(install/"usr/include"),
                        "-L"+str(install/"usr/lib"),str(ALPINE_SOURCE/"testdata/gles.c"),"-lEGL","-lGLESv2",
                        "-Wl,--allow-shlib-undefined","-o",fixture],check=True)
        fixture_output.parent.mkdir(parents=True, exist_ok=True)
        fixture_output.write_bytes(gzip.compress(fixture.read_bytes(), mtime=0))
    return src, install/"usr/lib", sysroot/"usr/lib"

def pack(work, src, lib, syslib, output):
    prefix = "usr/lib/kw/virgl/"
    notices = "usr/share/licenses/unkernel-virgl/"
    entries = {"usr/bin/kw-gl": ((ALPINE_SOURCE/"kw-gl").read_bytes(), 0o755)}
    for soname in ["libgallium-26.1.6.so", "libEGL.so.1", "libGLESv2.so.2", "libgbm.so.1", "gbm/dri_gbm.so"]:
        entries[prefix+soname] = ((lib/soname).read_bytes(), 0o755)
    for soname in ["libdrm.so.2","libz.so.1"]:
        entries[prefix+soname] = ((syslib/soname).read_bytes(), 0o755)
    for p in sorted((src/"licenses").rglob("*")):
        if p.is_file():
            entries[notices+"mesa/"+str(p.relative_to(src/"licenses"))] = (p.read_bytes(), 0o644)
    entries[notices+"mesa/license.rst"] = ((src/"docs/license.rst").read_bytes(), 0o644)
    # Retain component copyright statements in addition to Mesa's license texts.
    noticeset = set()
    for root in ("src","include"):
        for p in (src/root).rglob("*"):
            if p.suffix.lower() in (".h", ".c", ".cpp", ".cc", ".py", ".rs"):
                for line in p.read_text(errors="replace").splitlines()[:100]:
                    if re.search(r'(?i)(?:copyright|SPDX-FileCopyrightText:)\s*(?:\(c\)|©|[1-2]\d{3})',line):
                        noticeset.add(line.strip(" /*#\t"))
    entries[notices+"mesa/COPYRIGHT"] = (("\n".join(sorted(noticeset))+"\n").encode(),0o644)
    zsrc = fetch(work, "zlib-source.tar.gz", "https://zlib.net/fossils/zlib-1.4.tar.gz",
                 "02dd159783677a749c04adbdd02b55b8a2bcc7e054f51b76b549199a916ad584")
    with tarfile.open(zsrc) as t:
        entries[notices+"zlib-LICENSE"] = (t.extractfile("zlib-1.4/LICENSE").read(), 0o644)
    drm = fetch(work, "libdrm-source.tar.xz", "https://dri.freedesktop.org/libdrm/libdrm-2.4.134.tar.xz",
                "ac5e74d157830eb8bee44c6a6bf3ad49774ef0dd2a72bdad74a8f20308b52a95")
    with tarfile.open(drm) as t:
        texts = set()
        for m in t.getmembers():
            if m.isfile() and m.name.endswith((".h",".c")):
                head = t.extractfile(m).read(32000)
                texts.update(b for b in re.findall(rb"/\*.*?\*/", head, re.S) if b"copyright" in b.lower())
        entries[notices+"libdrm-COPYRIGHT"] = (b"\n\n".join(sorted(texts))+b"\n",0o644)
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=output.parent) as tmp:
        stage = Path(tmp) / output.name
        with stage.open("wb") as f, gzip.GzipFile(fileobj=f, filename="", mode="wb", mtime=0) as z, tarfile.open(fileobj=z, mode="w|") as t:
            for name, (data, mode) in sorted(entries.items()):
                info = tarfile.TarInfo(name)
                info.size, info.mode = len(data), mode
                t.addfile(info, io.BytesIO(data))
        stage.replace(output)

if __name__ == "__main__":
    ap=argparse.ArgumentParser(description=__doc__)
    ap.add_argument("workdir", type=Path)
    ap.add_argument("--zig", default="zig")
    ap.add_argument("--output", type=Path, required=True)
    ap.add_argument("--fixture", type=Path)
    ap.add_argument("-j", type=int, default=8)
    opt=ap.parse_args()
    work=opt.workdir.resolve()
    work.mkdir(parents=True,exist_ok=True)
    zig = shutil.which(opt.zig)
    if not zig or subprocess.check_output([zig, "version"], text=True).strip() != "0.15.2":
        raise SystemExit("building Mesa requires Zig 0.15.2")
    zig = str(Path(zig).resolve())
    pack(work, *build(work, zig, opt.j, opt.fixture), opt.output)
