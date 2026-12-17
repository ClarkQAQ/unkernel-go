"""Run the upstream Wasm suites on the local compiler without vendoring their data."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import zipfile

FORK = Path(__file__).resolve().parents[1] / "pkg/wazero"
MODULE = "github.com/tetratelabs/wazero@v1.12.0"
SUM = "h1:DuWcpNu/FzgEXgGBDp8J1Spc+CWOvvtvVyjKlaZopYU="
SUITES = ("spectest", "engine", "fuzzcases", "filecache")


def main():
    env = {**os.environ, "GOWORK": "off"}
    env.setdefault("CGO_ENABLED", "0")
    with tempfile.TemporaryDirectory(prefix="unkernel-wazero-") as tmp:
        upstream = json.loads(subprocess.check_output(
            ["go", "mod", "download", "-json", MODULE], cwd=tmp, env=env,
        ))
        if upstream["Sum"] != SUM:
            sys.exit("unexpected wazero module checksum")
        source = Path(tmp) / MODULE
        shutil.copytree(FORK, source)
        paths = [f"internal/integration_test/{suite}/" for suite in SUITES]
        folders = tuple(f"{MODULE}/{path}" for path in paths)
        with zipfile.ZipFile(upstream["Zip"]) as archive:
            archive.extractall(tmp, (name for name in archive.namelist() if name.startswith(folders)))
        return subprocess.run(
            ["go", "test", "-mod=readonly", "-count=1", "-timeout=6m", *sys.argv[1:],
             *[f"./{path}..." for path in paths]], cwd=source, env=env,
        ).returncode


if __name__ == "__main__":
    sys.exit(main())
