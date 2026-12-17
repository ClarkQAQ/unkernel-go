"""Compare two unkernel-window binaries or renderers on the same offline guest."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import statistics
import subprocess
import sys
import tempfile

DESKTOP = {"labwc": "labwc", "dock": "resized desktop and Dock",
           "foot": "foot", "secondFoot": "foot state:inactive"}
BROWSER = {name: name for name in ("mapped", "paint", "interactive", "click", "scroll")}


def digest(path):
    with path.open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


def worker_arch(path):
    info = subprocess.check_output(["go", "version", "-m", path], text=True)
    return re.search(r"\bGOARCH=(\w+)", info)[1]


def milliseconds(log, label):
    match = re.search(r"\b" + re.escape(label) + r" (\d[^\s]*)", log)
    if not match:
        raise ValueError(f"missing {label} in {log}")
    scale = {"m": 60000, "s": 1000, "ms": 1, "µs": 1e-3, "ns": 1e-6}
    parts = re.findall(r"([\d.]+)(ms|µs|ns|s|m)", match[1])
    if "".join(n + unit for n, unit in parts) != match[1]:
        raise ValueError(f"invalid duration {match[1]}")
    return round(sum(float(n) * scale[unit] for n, unit in parts), 3)


def measure(exe, home, assets, app, renderer=""):
    home.mkdir(parents=True, exist_ok=True)
    env = dict(os.environ, HOME=str(home), XDG_CACHE_HOME=str(home), LOCALAPPDATA=str(home),
               BENCH_CACHE=str(home / "cache"), UNKERNEL_TEST_ASSETS_DIR=str(assets),
               UNKERNEL_TEST_BROWSER="" if app == "desktop" else app,
               UNKERNEL_TEST_WINDOW_FIREFOX="", UNKERNEL_TEST_RENDERER=renderer)
    test = "TestWindowDesktop" if app == "desktop" else "TestWindowBrowser"
    cmd = [exe, "-test.run", f"^{test}$", "-test.v", "-test.timeout", "4m"]
    if sys.platform == "darwin":
        cmd = ["/usr/bin/time", "-l", *cmd]
    result = subprocess.run(cmd, env=env, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    log = result.stdout
    if result.returncode or f"--- PASS: {test} " not in log:
        raise RuntimeError(log)
    fields = DESKTOP if app == "desktop" else BROWSER
    sample = {key: milliseconds(log, label) for key, label in fields.items()}
    if renderer and app == "desktop":
        sample["drag"] = milliseconds(log, "drag")
        sample["dragFPS"] = float(re.search(r"dragFPS ([\d.]+)", log)[1])
    if m := re.search(r"([\d.]+) real\s+([\d.]+) user\s+([\d.]+) sys", log):
        sample["cpuSeconds"] = round(float(m[2]) + float(m[3]), 3)
        sample["cpuPercent"] = round(100 * sample["cpuSeconds"] / float(m[1]), 1)
    if m := re.search(r"(\d+)\s+maximum resident set size", log):
        sample["rssMiB"] = round(int(m[1]) / 1048576, 1)
    if m := re.search(r"JIT blocks (\d+)", log):
        sample["jitCompiled"] = int(m[1])
    return sample


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--baseline", type=Path)
    mode.add_argument("--renderers", action="store_true", help="compare software and virgl with one worker")
    parser.add_argument("--worker", type=Path, required=True)
    parser.add_argument("--assets-dir", type=Path, default=Path("dist/assets"))
    parser.add_argument("--rounds", type=int, default=5)
    args = parser.parse_args()
    if args.rounds < 1:
        parser.error("rounds must be positive")
    worker = args.worker.resolve()
    workers = ({"software": worker, "virgl": worker} if args.renderers
               else {"baseline": args.baseline.resolve(), "go": worker})
    arch = {k: worker_arch(p) for k, p in workers.items()}
    target = arch["virgl" if args.renderers else "go"]
    host_arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine(), platform.machine())
    if sys.platform == "darwin" and subprocess.check_output(
            ["/usr/sbin/sysctl", "-in", "hw.optional.arm64"], text=True).strip() == "1":
        host_arch = "arm64"
    assets = args.assets_dir.resolve()
    apps = ("desktop", "firefox")
    results = []
    report = {
        "platform": f"{sys.platform}/{target}", "rounds": args.rounds,
        "hostArch": host_arch, "workerArch": arch,
        "rosetta": sys.platform == "darwin" and host_arch == "arm64" and target == "amd64",
        "workers": {k: digest(p) for k, p in workers.items()},
        "assets": {k: digest(assets / k) for k in ("window.erofs", "unkernel.wasm", "wland.wasm")},
        "results": results,
    }
    if args.renderers:
        report["assets"]["virgl.wasm"] = digest(assets / "virgl.wasm")
    with tempfile.TemporaryDirectory() as tmp:
        for i in range(args.rounds + 1):
            for app in apps:
                for host in (reversed(workers) if i % 2 else workers):
                    sample = measure(workers[host], Path(tmp) / host / app, assets, app,
                                     host if args.renderers else "")
                    results.append({"round": i, "host": host, "app": app, **sample})
                    print(i, host, app, sample, file=sys.stderr, flush=True)
    medians = report["warmMedians"] = {}
    for app in apps:
        medians[app] = {}
        for host in workers:
            rows = [r for r in results if r["round"] and r["app"] == app and r["host"] == host]
            medians[app][host] = {k: statistics.median(r[k] for r in rows)
                                  for k in rows[0] if k not in ("round", "host", "app")}
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
