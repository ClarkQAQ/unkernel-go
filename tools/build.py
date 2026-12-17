"""Prepare assets, build the Go tools, or assemble a release archive."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import gzip
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.request
import zipfile

ROOT = Path(__file__).resolve().parents[1]
TOOLS = ROOT / "tools/guest"
UNKERNEL_RELEASE = "v0.3.0-261208-e33fa0c"
WLAND_RELEASE = "v0.1.0-261208-e72f4c9"
WLAND_COMMIT = "e72f4c9c7577b7549a80096d028f5d255aa86df0"
UNKERNEL_URL = f"https://github.com/pithings/unkernel/releases/download/{UNKERNEL_RELEASE}"
WLAND_URL = f"https://github.com/pithings/wland/releases/download/{WLAND_RELEASE}"
WLAND_ARCHIVE_SHA256 = "14125b134a8772a858565dcd8dd5de5b531c2e53a570cc6c2bff9a00c0ebe0cb"
WLANDR_SHA256 = "eacd7d46be71dc0631159e0c95a999e6e480c795a42dacad14503b24dccf6916"
ALPINE_URL = "https://dl-cdn.alpinelinux.org/alpine/v3.24"
WINDOW_BUILDS = ("window.erofs", "window-packages.txt")
CORE_DOWNLOADS = {
    "unkernel.wasm": "d22b3b9da315ac1ac3f4553eb3df3b9f3387d5ca4d62182189722f44e3f1085e",
    "unkernel-smp.wasm": "eb96c54d2a0bc77cf40681dd35ba35fab7f95b76a37b3678c8702f0ef27b05ea",
    "alpine.erofs": "dc82c43f120ba8e0ff9444dc80da489519c8e97fcd9c979b99630e12f297046a",
    "virgl.wasm": "8d0fa5ff9ac7c9360f82fd3d88b530e2d9510076d0d6fef0a7ff2cb344d35979",
}
DESKTOP_DOWNLOADS = {
    "kwvk-naga.wasm": "62e1aaeb43fcff7eb0696137816f6f3de628294565f44d89e73e672c51c0efae",
    "wland.wasm": "d0fb4889ca4a79dc41e28295a2af4e044847070d8ca1299c2b229c89df45ab9f",
}
WINDOW_DOWNLOADS = {"wland.wasm": DESKTOP_DOWNLOADS["wland.wasm"]}
LICENSE_NAME = re.compile(
    r"(?:LICENSE|LICENCE|COPYING|COPYRIGHT|NOTICE|NOTICES|PATENTS|UNLICENSE)(?:[-_.].*)?",
    re.IGNORECASE,
)


def sha256(path):
    with path.open("rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def asset_digests(profile):
    assets = CORE_DOWNLOADS.copy()
    if profile != "window":
        assets["mesa-virgl.tar.gz"] = None
    if profile == "desktop":
        assets.update(DESKTOP_DOWNLOADS)
        assets["drivers.tar.gz"] = None
    elif profile == "window":
        del assets["alpine.erofs"]
        assets.update(WINDOW_DOWNLOADS)
        assets.update(dict.fromkeys(WINDOW_BUILDS))
    return assets


def usable(path, digest=None):
    return path.is_file() and path.stat().st_size > 0 and (not digest or sha256(path) == digest)


def require_files(directory, files):
    for name, digest in files.items():
        path = directory / name
        if not usable(path, digest):
            raise ValueError(f"missing or invalid file: {path}")


def download(url, path, digest):
    print(f"Downloading {url}", flush=True)
    request = urllib.request.Request(url, headers={"User-Agent": "unkernel-go-build"})
    with urllib.request.urlopen(request, timeout=60) as response, path.open("wb") as output:
        shutil.copyfileobj(response, output)
    require_files(path.parent, {path.name: digest})


def publish(stage, directory):
    directory.mkdir(parents=True, exist_ok=True)
    for path in stage.iterdir():
        path.replace(directory / path.name)


def mesa(args, output, fixture):
    subprocess.run(
        [
            sys.executable, TOOLS / "build_mesa.py", args.dist / ".build/mesa",
            "--zig", args.zig, "--output", output, "--fixture", fixture, "-j", str(args.jobs),
        ],
        check=True,
    )


def window_image(args, work, stage):
    cache = args.dist / ".build/window"
    sources = TOOLS / "window"
    base = work / "base"
    base.mkdir()
    for name in ("unkernel.wasm", "alpine.erofs"):
        source = stage / name if (stage / name).is_file() else args.dist / "assets" / name
        shutil.copyfile(source, base / name)

    env = {**os.environ, "CGO_ENABLED": "0", "GOWORK": "off"}
    host = json.loads(go_command(["env", "-json", "GOHOSTOS", "GOHOSTARCH"], env, capture=True))
    env.update(GOOS=host["GOHOSTOS"], GOARCH=host["GOHOSTARCH"])
    cli = work / ("unkernel.exe" if env["GOOS"] == "windows" else "unkernel")
    go_command(["build", "-mod=readonly", "-tags", "nofakecgo", "-o", cli, "./cmd/unkernel"], env)
    guest = [cli, "run", "--assets-dir", base, "--renderer", "off", "--net", "off", "--user", "root",
             "--memory", "2048", "--mount", f"{cache}:/packages:ro"]

    def fetch(url, path, digest=None):
        if usable(path, digest):
            return
        path.parent.mkdir(parents=True, exist_ok=True)
        temp = path.with_name(path.name + ".part")
        download(url, temp, digest)
        temp.replace(path)

    # Let Alpine resolve and verify its own packages. Host downloads also work
    # when the builder cannot use direct networking from the guest.
    for repo in ("main", "community"):
        index = f"{repo}/aarch64/APKINDEX.tar.gz"
        fetch(f"{ALPINE_URL}/{index}", cache / index)
    packages = (sources / "packages").read_text().split()
    paths = subprocess.check_output([
        *guest, "--", "/sbin/apk", "--no-cache", "--no-network", "--repositories-file", "/dev/null",
        "-X", "/packages/main", "-X", "/packages/community", "fetch", "--simulate", "-R", "--url",
        "erofs-utils", "librime-tools", *packages,
    ], text=True).splitlines()
    files = [path.removeprefix("/packages/") for path in paths if path.startswith("/packages/")]
    with ThreadPoolExecutor(args.jobs) as pool:
        list(pool.map(lambda path: fetch(f"{ALPINE_URL}/{path}", cache / path), files))
    relay = "wlandr-link-linux-arm64.tar.gz"
    fetch(f"{WLAND_URL}/{relay}", cache / relay, WLANDR_SHA256)
    mesa_script = TOOLS / "build_mesa.py"
    driver = cache / "mesa-wayland.tar.gz"
    if not usable(driver) or driver.stat().st_mtime < mesa_script.stat().st_mtime:
        subprocess.run([sys.executable, mesa_script, args.dist / ".build/mesa-wayland",
                        "--zig", args.zig, "--wayland", "--output", driver, "-j", str(args.jobs)], check=True)
    version = re.search(r"/firefox-([0-9.]+)-r\d+\.apk", "\n".join(files))
    if not version:
        raise ValueError("missing Alpine Firefox version")
    firefox = f"https://archive.mozilla.org/pub/firefox/releases/{version[1]}"
    sums = cache / f"firefox-{version[1]}-SHA256SUMS"
    fetch(f"{firefox}/SHA256SUMS", sums)
    locale = "linux-aarch64/xpi/zh-CN.xpi"
    digests = {name: digest for digest, name in (line.split(maxsplit=1) for line in sums.read_text().splitlines())}
    fetch(f"{firefox}/{locale}", cache / "zh-CN.xpi", digests[locale])
    subprocess.run([
        *guest, "--disk", work / "stage.raw", "--mount", f"{sources}:/window:ro",
        "--mount", f"{stage}:/out", "--", "/bin/sh", "/window/build.sh",
    ], check=True)
    require_files(stage, dict.fromkeys(WINDOW_BUILDS))


def prepare_assets(args):
    directory = args.dist / "assets"
    required = asset_digests(args.profile)
    if args.from_dir:
        require_files(args.from_dir, required)
    elif args.profile == "window":
        required = {**CORE_DOWNLOADS, **WINDOW_DOWNLOADS}
    elif "drivers.tar.gz" in required and not usable(directory / "drivers.tar.gz") and not args.upstream:
        raise ValueError("building desktop assets requires --upstream or --from-dir")

    with tempfile.TemporaryDirectory(prefix=".assets-", dir=args.dist) as tmp:
        work = Path(tmp)
        stage = work / "assets"
        stage.mkdir()
        for name, digest in required.items():
            path = stage / name
            if args.from_dir:
                shutil.copyfile(args.from_dir / name, path)
            elif usable(directory / name, digest):
                continue
            elif name == "wland.wasm":
                archive = work / "wland.tgz"
                download(f"{WLAND_URL}/wland.tgz", archive, WLAND_ARCHIVE_SHA256)
                with tarfile.open(archive) as package:
                    with package.extractfile("package/dist/wland.wasm") as source, path.open("wb") as output:
                        shutil.copyfileobj(source, output)
            elif name == "drivers.tar.gz":
                subprocess.run(
                    [
                        sys.executable, TOOLS / "build_drivers.py", args.upstream,
                        "--zig", args.zig, "--output", path,
                    ],
                    check=True,
                )
            elif name == "mesa-virgl.tar.gz":
                mesa(args, path, work / "gles-check.gz")
            else:
                download(f"{UNKERNEL_URL}/{name}", path, digest)
            require_files(stage, {name: digest})
        if args.profile == "window" and not args.from_dir:
            window_image(args, work, stage)
        publish(stage, directory)
        if (work / "gles-check.gz").is_file():
            fixture_dir = args.dist / "fixtures"
            fixture_dir.mkdir(exist_ok=True)
            (work / "gles-check.gz").replace(fixture_dir / "gles-check.gz")
    print(directory)


def build_wland_fixture(args, work, output):
    if not args.wland:
        raise ValueError("building the Wayland fixture requires --wland")
    revision = subprocess.check_output(["git", "-C", args.wland, "rev-parse", "HEAD"], text=True).strip()
    if revision != WLAND_COMMIT:
        raise ValueError(f"expected wland checkout at {WLAND_COMMIT}")
    zig = shutil.which(args.zig16)
    if not zig or subprocess.check_output([zig, "version"], text=True).strip() != "0.16.0":
        raise ValueError("building the Wayland fixture requires Zig 0.16.0 via --zig16 or PATH")
    zig = Path(zig).resolve()
    executable = work / "wland-fixture"
    subprocess.run(
        [
            zig, "build-exe", "-target", "aarch64-linux-musl", "-O", "ReleaseSmall",
            "--dep", "core", "-Mroot=test/fixture/main.zig", "-Mcore=core/src/root.zig",
            f"-femit-bin={executable}", "--cache-dir", work / "zig-cache",
        ],
        cwd=args.wland,
        check=True,
    )
    with executable.open("rb") as source, output.open("wb") as file:
        with gzip.GzipFile(filename="", fileobj=file, mode="wb", mtime=0) as compressed:
            shutil.copyfileobj(source, compressed)


def prepare_fixtures(args):
    directory = args.dist / "fixtures"
    names = ["threads.wasm"]
    if args.profile == "desktop":
        names += ["wland-fixture.gz", "gles-check.gz"]
    if args.from_dir:
        require_files(args.from_dir, dict.fromkeys(names))

    with tempfile.TemporaryDirectory(prefix=".fixtures-", dir=args.dist) as tmp:
        work = Path(tmp)
        stage = work / "fixtures"
        stage.mkdir()
        for name in names:
            output = stage / name
            if args.from_dir:
                shutil.copyfile(args.from_dir / name, output)
            elif usable(directory / name):
                continue
            elif name == "threads.wasm":
                subprocess.run(
                    [args.wat2wasm, "--enable-threads", ROOT / "internal/guestwasi/testdata/threads.wat", "-o", output],
                    check=True,
                )
            elif name == "wland-fixture.gz":
                build_wland_fixture(args, work, output)
            else:
                mesa(args, work / "mesa-virgl.tar.gz", output)
            require_files(stage, {name: None})
        publish(stage, directory)
    print(directory)


def go_command(arguments, env, capture=False):
    if capture:
        return subprocess.check_output(["go", *arguments], cwd=ROOT, env=env, text=True)
    subprocess.run(["go", *arguments], cwd=ROOT, env=env, check=True)


def go_target(args):
    env = {**os.environ, "CGO_ENABLED": "0", "GOWORK": "off"}
    default = json.loads(go_command(["env", "-json", "GOOS", "GOARCH"], env, capture=True))
    goos = args.goos or default["GOOS"]
    goarch = args.goarch or default["GOARCH"]
    target = f"{goos}/{goarch}"
    if target not in go_command(["tool", "dist", "list"], env, capture=True).splitlines():
        raise ValueError(f"unsupported Go target: {target}")
    env.update(GOOS=goos, GOARCH=goarch)
    return env, f"{goos}-{goarch}"


def commands(profile):
    if profile == "window":
        return ["./cmd/unkernel-window"]
    result = ["./cmd/unkernel", "./cmd/unkernel-precompile"]
    if profile == "desktop":
        result.append("./cmd/unkernel-desktop")
    return result


def compile_tools(profile, directory, env):
    directory.mkdir(parents=True, exist_ok=True)
    go_command(
        ["build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-tags", "nofakecgo",
         "-o", str(directory) + os.sep, *commands(profile)],
        env,
    )


def build(args):
    env, target = go_target(args)
    directory = args.dist / "bin" / target
    with tempfile.TemporaryDirectory(prefix=".bin-", dir=args.dist) as tmp:
        stage = Path(tmp)
        compile_tools(args.profile, stage, env)
        publish(stage, directory)
    print(directory)


def json_stream(source):
    decoder = json.JSONDecoder()
    # go list emits one pretty-printed JSON object per package.
    position = 0
    while position < len(source):
        if source[position].isspace():
            position += 1
            continue
        item, position = decoder.raw_decode(source, position)
        yield item


def copy_dependency_licenses(profile, directory, env):
    packages = go_command(
        ["list", "-mod=readonly", "-tags", "nofakecgo", "-deps", "-json=Dir,Module", *commands(profile)],
        env,
        capture=True,
    )
    modules = {}
    for package in json_stream(packages):
        module = package.get("Module")
        if not module or module.get("Main"):
            continue
        info = module.get("Replace", module)
        root = Path(info["Dir"])
        leaf = Path(package["Dir"])
        paths = [leaf, *leaf.parents]
        key = (module["Path"], module.get("Version", ""), root)
        modules.setdefault(key, set()).update(path for path in paths if path.is_relative_to(root))

    go_root = Path(go_command(["env", "GOROOT"], env, capture=True).strip())
    version = go_command(["env", "GOVERSION"], env, capture=True).strip()
    modules[("stdlib", version, go_root)] = {go_root}
    for (name, version, root), paths in sorted(modules.items()):
        dest = directory / f"{name}@{version}"
        copied = False
        for path in sorted(paths):
            for file in sorted(path.iterdir()):
                if file.is_file() and LICENSE_NAME.fullmatch(file.name):
                    target = dest / file.relative_to(root)
                    target.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copyfile(file, target)
                    copied = True
        if not copied:
            raise ValueError(f"no license or notice files found for {name} {version}")


def write_archive(path, bundle, windows):
    if windows:
        with zipfile.ZipFile(path, "w", compression=zipfile.ZIP_DEFLATED) as archive:
            for file in sorted(bundle.rglob("*")):
                if file.is_file():
                    archive.write(file, file.relative_to(bundle.parent).as_posix())
    else:
        with tarfile.open(path, "w:gz") as archive:
            archive.add(bundle, arcname=bundle.name)


def package(args):
    env, target = go_target(args)
    assets = asset_digests(args.profile)
    source = args.dist / "assets"
    require_files(source, assets)
    for path in (ROOT / "LICENSE", ROOT / "docs/third-party.md"):
        if not path.is_file():
            raise ValueError(f"missing distribution document: {path}")

    name = f"unkernel-go-{args.profile}-{target}"
    windows = env["GOOS"] == "windows"
    filename = name + (".zip" if windows else ".tar.gz")
    with tempfile.TemporaryDirectory(prefix=".package-", dir=args.dist) as tmp:
        work = Path(tmp)
        bundle = work / name
        compile_tools(args.profile, bundle, env)
        asset_dir = bundle / "assets"
        asset_dir.mkdir()
        for asset in assets:
            shutil.copyfile(source / asset, asset_dir / asset)
        shutil.copyfile(ROOT / "LICENSE", bundle / "LICENSE")
        shutil.copytree(ROOT / "docs/licenses", bundle / "docs/licenses")
        shutil.copyfile(ROOT / "docs/third-party.md", bundle / "docs/third-party.md")
        copy_dependency_licenses(args.profile, bundle / "docs/licenses/go", env)
        sums = [
            f"{sha256(path)}  {path.relative_to(bundle).as_posix()}\n"
            for path in sorted(bundle.rglob("*"))
            if path.is_file()
        ]
        (bundle / "SHA256SUMS").write_text("".join(sums), encoding="utf-8", newline="\n")
        write_archive(work / filename, bundle, windows)
        (work / filename).replace(args.dist / filename)
    print(args.dist / filename)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subparsers = parser.add_subparsers(dest="command", required=True)
    for name, action, help_text in (
        ("assets", prepare_assets, "Download, build, or import runtime assets."),
        ("fixtures", prepare_fixtures, "Build or import guest test fixtures."),
        ("build", build, "Build the selected command-line tools."),
        ("package", package, "Build a release archive with adjacent runtime assets."),
    ):
        command = subparsers.add_parser(name, help=help_text, description=help_text)
        command.set_defaults(action=action)
        command.add_argument("--dist", default=ROOT / "dist", type=Path, help="output directory (default: dist)")
        profiles = ("core", "desktop") if name == "fixtures" else ("core", "desktop", "window")
        command.add_argument("--profile", choices=profiles, default="core")
        if name in ("build", "package"):
            command.add_argument("--goos", help="target GOOS (default: configured Go target)")
            command.add_argument("--goarch", help="target GOARCH (default: configured Go target)")
        else:
            command.add_argument("--from-dir", type=Path, help="import existing files instead of downloading or building them")
            command.add_argument("--zig", default="zig", help="path to Zig 0.15.2 for Alpine builds")
            command.add_argument("--jobs", default=min(8, os.cpu_count() or 1), type=int, help="parallel jobs for Mesa or Alpine downloads")
        if name == "assets":
            command.add_argument("--upstream", type=Path, help=f"unkernel source checkout at {UNKERNEL_RELEASE}")
        if name == "fixtures":
            command.add_argument("--wland", type=Path, help=f"wland source checkout at {WLAND_RELEASE}")
            command.add_argument("--zig16", default="zig", help="path to Zig 0.16.0 for the Wayland fixture")
            command.add_argument("--wat2wasm", default="wat2wasm", help="path to WABT wat2wasm")
    args = parser.parse_args()
    if getattr(args, "jobs", 1) < 1:
        parser.error("--jobs must be positive")
    args.dist = args.dist.resolve()
    try:
        args.dist.mkdir(parents=True, exist_ok=True)
        args.action(args)
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError, tarfile.TarError) as error:
        parser.exit(1, f"{args.command}: {error}\n")


if __name__ == "__main__":
    main()
