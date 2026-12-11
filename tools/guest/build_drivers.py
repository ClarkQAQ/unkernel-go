"""Build Alpine graphics drivers and optional Vulkan and VA test programs."""
import argparse
import gzip
import hashlib
import io
import json
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import urllib.request

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("upstream", type=Path)
parser.add_argument("--zig", default="zig")
parser.add_argument("--output", required=True, type=Path)
parser.add_argument("--fixtures", type=Path)
args = parser.parse_args()
root = args.upstream.resolve()
zig = shutil.which(args.zig)
if not zig:
    raise SystemExit("Zig 0.15.2 compiler not found")
zig = str(Path(zig).resolve())
if subprocess.check_output([zig, "version"], text=True).strip() != "0.15.2":
    raise SystemExit("building Alpine drivers requires Zig 0.15.2")
out = args.output.resolve()
out.parent.mkdir(parents=True, exist_ok=True)
fixture_dir = args.fixtures.resolve() if args.fixtures else None
video_test = Path(__file__).resolve().parents[2] / "desktop/alpine/testdata/video.c"
commit = subprocess.check_output(["git", "-C", root, "rev-parse", "HEAD"], text=True).strip()
if commit != "e33fa0cd7c874eda0f3d586eb58832b14ccea7b1":
    raise SystemExit("expected unkernel checkout at e33fa0cd7c874eda0f3d586eb58832b14ccea7b1")

def download(url, checksum):
    with urllib.request.urlopen(url) as r:
        data = r.read()
    if hashlib.sha256(data).hexdigest() != checksum:
        raise ValueError("invalid checksum for " + url)
    return data

def files(url, checksum):
    with tarfile.open(fileobj=io.BytesIO(download(url, checksum)), mode="r:gz") as archive:
        return {p.name: archive.extractfile(p).read() for p in archive if p.isfile()}

with tempfile.TemporaryDirectory() as tmp:
    work = Path(tmp)
    for kind, archive in [
        ("include/", files("https://codeload.github.com/KhronosGroup/Vulkan-Headers/tar.gz/refs/tags/v1.4.309", "437925ada160d86ed763d29dcb9318c1bb0d024d7deaf77bc7c170b8eb6b6f10")),
        ("va/", files("https://codeload.github.com/intel/libva/tar.gz/refs/tags/2.22.0", "467c418c2640a178c6baad5be2e00d569842123763b80507721ab87eb7af8735")),
    ]:
        for name, data in archive.items():
            name = name.split("/", 1)[-1]
            if name.startswith(kind) and name.endswith((".h", ".in")):
                p = work / name
                p.parent.mkdir(parents=True, exist_ok=True)
                p.write_bytes(data)
    version = (work / "va/va_version.h.in").read_text()
    for k,v in zip(["MAJOR_VERSION","MINOR_VERSION","MICRO_VERSION","VERSION"], ["1","22","0","1.22.0"]):
        version = version.replace("@VA_API_" + k + "@", v)
    (work / "va/va_version.h").write_text(version)
    drivers = {}
    for name, sources, dest in [
        ("libvulkan_kw.so", ["vk/icd/" + p + ".c" for p in ["icd", "link", "spirv", "wsi"]], "usr/lib/kw/"),
        ("kw_drv_video.so", ["va/driver/kwva.c"], "usr/lib/dri/"),
    ]:
        subprocess.run([zig, "cc", "-target", "aarch64-linux-musl", "-mcpu=generic", "-O2", "-g0", "-s", "-fPIC", "-fvisibility=hidden", "-Iinclude", "-I.", "-D_GNU_SOURCE", "-shared", "-Wl,-soname," + name, "-o", name, *[root/p for p in sources], "-lpthread", "-ldl", "-lm"], cwd=work, check=True)
        drivers[dest + name] = (work / name).read_bytes()
    # Alpine APKv2 concatenates signed gzip members. The library is in its data member.
    apk = download("https://dl-cdn.alpinelinux.org/alpine/v3.24/main/aarch64/vulkan-loader-1.4.347-r0.apk", "b6fc863a1d9f2f8d035bbcf49bf320f3e7212d4f402df80c7f893a4c6e2e0bc1")
    with tarfile.open(fileobj=io.BytesIO(gzip.decompress(apk)), mode="r:", ignore_zeros=True) as t:
        drivers["usr/lib/libvulkan.so.1.4.347"] = t.extractfile("usr/lib/libvulkan.so.1.4.347").read()
    if fixture_dir:
        fixture_dir.mkdir(parents=True, exist_ok=True)
        cc = [zig, "cc", "-target", "aarch64-linux-musl", "-mcpu=generic", "-O2", "-s", "-dynamic", "-Iinclude", "-I."]
        (work / "libvulkan.so.1").write_bytes(drivers["usr/lib/libvulkan.so.1.4.347"])
        for name in ["vk-compute", "vk-triangle", "vk-flat", "vk-sets", "vk-headless"]:
            subprocess.run([*cc, root / "test/vk/guest" / (name + ".c"), work / "libvulkan.so.1", "-o", fixture_dir / name], cwd=work, check=True)
        for name, src in [("h264-readback", video_test), ("va-decode", root / "va/test/va-decode.c"), ("va-encode", root / "va/test/va-encode.c")]:
            subprocess.run([*cc, src, "-ldl", "-o", fixture_dir / name], cwd=work, check=True)
    drivers["usr/lib/kw/wlandr"] = files("https://github.com/pithings/wland/releases/download/v0.1.0-261208-e72f4c9/wlandr-link-linux-arm64.tar.gz", "eacd7d46be71dc0631159e0c95a999e6e480c795a42dacad14503b24dccf6916")["wlandr"]
    drivers["usr/share/vulkan/icd.d/kw_icd.json"] = json.dumps({"file_format_version":"1.0.0","ICD":{"library_path":"/usr/lib/kw/libvulkan_kw.so","api_version":"1.0.314"}}).encode()
    links = {"usr/lib/dri/virtio_gpu_drv_video.so":"kw_drv_video.so","usr/lib/libvulkan.so.1":"libvulkan.so.1.4.347"}
    with tempfile.TemporaryDirectory(dir=out.parent) as tmp:
        stage = Path(tmp) / out.name
        with stage.open("wb") as f, gzip.GzipFile(fileobj=f, filename="", mode="wb", mtime=0) as gz, tarfile.open(fileobj=gz, mode="w|") as t:
            for name in sorted(drivers.keys() | links.keys()):
                meta = tarfile.TarInfo(name)
                meta.mode = 0o644 if name.endswith(".json") else 0o755
                if name in links:
                    meta.type, meta.linkname = tarfile.SYMTYPE, links[name]
                    t.addfile(meta)
                else:
                    meta.size = len(drivers[name])
                    t.addfile(meta, io.BytesIO(drivers[name]))
        stage.replace(out)
