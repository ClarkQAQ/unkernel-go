// Compare with the upstream Node SDK or another build of the Go worker.
import { createHash } from "node:crypto";
import { spawn, execFileSync } from "node:child_process";
import {
  createReadStream,
  mkdtempSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  rmSync,
  statSync,
  writeFileSync,
  truncateSync,
} from "node:fs";
import os from "node:os";
import { gzipSync, gunzipSync } from "node:zlib";
import { createServer } from "node:http";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { createInterface } from "node:readline";
import { cpuSpeedup, browserTimings, median } from "./statistics.mjs";

const file = fileURLToPath(import.meta.url);
const root = path.resolve(path.dirname(file), "../..");
const args = process.argv.slice(2);
const nodeArch = process.arch === "x64" ? "amd64" : process.arch;

function hostArch() {
  if (process.platform === "darwin" &&
      execFileSync("/usr/sbin/sysctl", ["-in", "hw.optional.arm64"], { encoding: "utf8" }).trim() === "1")
    return "arm64";
  const machine = os.machine();
  return { x86_64: "amd64", aarch64: "arm64" }[machine] ?? machine;
}

function goVersionOf(executable) {
  return execFileSync(executable, ["--version"], { encoding: "utf8" }).trim();
}

const cpuJobs = [
  {
    name: "fork",
    script:
      "i=0; while [ $i -lt 128 ]; do /bin/true || exit; i=$((i+1)); done; echo $i",
    want: "128",
  },
  { name: "sort", script: "seq 30000 | sort -nr | head -1", want: "30000" },
  {
    name: "gzip",
    script: "seq 30000 | gzip | gunzip | tail -1",
    want: "30000",
  },
  {
    name: "apk",
    script: "apk info -e busybox >/dev/null && echo installed",
    want: "installed",
  },
];

async function nodeWorker(sdk) {
  const { createKernel } = await import(pathToFileURL(path.resolve(sdk)));
  const workloads = JSON.parse(readFileSync(0, "utf8"));
  const browser = process.env.BENCH_BROWSER;
  const vm = await createKernel({
    kernel: path.join(process.env.BENCH_ASSETS_DIR, "unkernel.wasm"),
    distro: path.join(process.env.BENCH_ASSETS_DIR, browser ? "window.erofs" : "alpine.erofs"),
    memoryMiB: browser ? 2048 : 256,
    cpus: 1,
    ...(process.env.BENCH_DISK
      ? {
          disks: [{ kind: "file", path: process.env.BENCH_DISK }],
          net: { kind: "net", backend: { kind: "direct" }, hostLoopback: true },
        }
      : {}),
  });
  const run = async (script) => {
    const r = await vm.exec("/bin/sh", ["-c", script], { user: browser ? "user" : "root" });
    if (r.exitCode !== 0)
      throw Error(`guest exit ${r.exitCode}: ${browser ? r.stdout : ""}\n${r.stderr}`);
    return r.stdout.trim();
  };
  try {
    if ((await run("cat /etc/alpine-release")) !== "3.24.4")
      throw Error("wrong Alpine image");
    console.log("READY");
    const values = {};
    for (const w of workloads) {
      const start = performance.now();
      const actual = await run(w.script);
      if (w.name === browser) values.events = actual;
      else if (actual !== w.want)
        throw Error(`${w.name}: got ${actual}, expected ${w.want}`);
      values[w.name] = performance.now() - start;
    }
    const stats = vm.kernel.jitStatsAll();
    values.jitCompiled = stats.compiled;
    values.jitFailed = stats.failed;
    console.log(JSON.stringify(values));
  } finally {
    await vm.stop();
  }
}

async function measure(program, argv, env, workloads) {
  const start = performance.now();
  const child = spawn(program, argv, {
    cwd: root,
    env: { ...process.env, ...env },
    stdio: ["pipe", "pipe", "inherit"],
    timeout: 180000,
  });
  const done = new Promise((resolve, reject) => {
    child.on("error", reject);
    child.on("exit", (c, s) =>
      c === 0 ? resolve() : reject(Error(`${program} failed: ${c ?? s}`)),
    );
  });
  done.catch(() => {});
  child.stdin.end(JSON.stringify(workloads));
  let boot, values;
  for await (const line of createInterface({ input: child.stdout })) {
    if (line === "READY") boot = performance.now() - start;
    else if (line.startsWith("{")) values = JSON.parse(line);
  }
  await done;
  if (!boot || !values) throw Error(`incomplete sample from ${program}`);
  if (values.jitFailed) throw Error(`${program} JIT compilation failed`);
  if (env.BENCH_BROWSER && workloads.length > 0) {
    Object.assign(values, browserTimings(values.events));
    delete values.events;
  }
  return { boot, ...values };
}

async function sha256(filename) {
  const hash = createHash("sha256");
  for await (const chunk of createReadStream(filename, { highWaterMark: 1 << 20 }))
    hash.update(chunk);
  return hash.digest("hex");
}

async function compare() {
  const value = (key, fallback) =>
    args.includes(key) ? args[args.indexOf(key) + 1] : fallback;
  const sdk = value("--sdk"),
    baseline = value("--baseline"),
    baselineDir = value("--baseline-assets-dir"),
    target = args.includes("--target-speedup")
      ? Number(value("--target-speedup"))
      : undefined,
    rounds = Number(value("--rounds", 5));
  const io = args.includes("--io");
  const browsers = ["chromium", "firefox"].filter((name) => args.includes("--" + name));
  const [browser] = browsers;
  if (
    Boolean(sdk) === Boolean(baseline) ||
    !Number.isSafeInteger(rounds) || rounds < 1 ||
    (args.includes("--baseline-assets-dir") && (!baseline || !baselineDir)) ||
    browsers.length > 1 || (io && browser) ||
    (target !== undefined && (io || browser || !Number.isFinite(target) || target <= 0))
  )
    throw Error(
      "usage: node tools/perf/compare.mjs (--sdk /path/to/unkernel/dist/node.mjs | --baseline PATH [--baseline-assets-dir PATH]) [--assets-dir PATH] [--rounds 5] [--worker PATH] [--io | --chromium | --firefox | --target-speedup NUMBER] [--precompiled] [--check]",
    );
  const reference = baseline ? "baseline" : "node";
  const upstream =
    sdk && JSON.parse(
      readFileSync(path.resolve(path.dirname(sdk), "../package.json"), "utf8"),
    ).version;
  if (sdk && upstream !== "0.3.0-261208-e33fa0c")
    throw Error("expected SDK 0.3.0-261208-e33fa0c");
  const assetsDir = path.resolve(
    value("--assets-dir", path.join(root, "dist/assets")),
  );
  const image = browser ? "window.erofs" : "alpine.erofs";
  const alpineImage = path.join(assetsDir, image);
  const kernel = await sha256(path.join(assetsDir, "unkernel.wasm"));
  const alpine = await sha256(alpineImage);
  const baselineAssets = path.resolve(baselineDir ?? assetsDir);
  const baselineKernel = baseline && await sha256(path.join(baselineAssets, "unkernel.wasm"));
  if (baselineDir && alpine !== await sha256(path.join(baselineAssets, image)))
    throw Error("the workers must use the same Alpine image");
  if (sdk && kernel !== await sha256(path.join(path.dirname(sdk), "unkernel.wasm")))
    throw Error("the two SDKs have different kernels");
  const tmp = mkdtempSync(path.join(os.tmpdir(), "unkernel-perf-"));
  const worker = value("--worker");
  const go = worker
    ? path.resolve(worker)
    : path.join(tmp, process.platform === "win32" ? "worker.exe" : "worker");
  const results = [];
  let jobs = cpuJobs,
    server;
  const precompiled = args.includes("--precompiled");
  let release = [];
  let goVersion, arch, workers, workerArch;
  if (browser) {
    const page = readFileSync(path.join(root, "cmd/unkernel-window/testdata/browser.html"), "utf8");
    const script = readFileSync(path.join(root, "tools/perf/browser.sh"), "utf8")
      .replace("<!-- browser.html -->", () => page);
    jobs = [{ name: browser, script: `export BROWSER=${browser}\n${script}` }];
  }
  if (io) {
    const bulk = Buffer.alloc(1024 * 1024, 0x5a);
    server = createServer((req, res) => {
      const body = req.url === "/bulk" ? bulk : Buffer.from("ok");
      res.writeHead(200, {
        "content-length": body.length,
        connection: "close",
      });
      res.end(body);
    });
    await new Promise((resolve, reject) => {
      server.on("error", reject);
      server.listen(0, "127.0.0.1", resolve);
    });
    const url = "http://10.0.2.2:" + server.address().port;
    jobs = [
      {
        name: "write2MiB",
        script:
          "dd if=/dev/wda of=/dev/wdb bs=64k count=32 conv=fsync 2>/dev/null && echo written",
        want: "written",
      },
      {
        name: "read2MiB",
        script:
          "echo 3 > /proc/sys/vm/drop_caches && dd if=/dev/wdb of=/dev/null bs=64k count=32 2>/dev/null && echo read",
        want: "read",
      },
      {
        name: "read32x4KiB",
        script:
          "echo 3 > /proc/sys/vm/drop_caches; i=0; while [ $i -lt 32 ]; do dd if=/dev/wdb of=/dev/null bs=4096 skip=$((i*31%512)) count=1 2>/dev/null || exit 1; i=$((i+1)); done; echo $i",
        want: "32",
      },
      {
        name: "http1MiB",
        script: "wget -T 5 -qO- " + url + "/bulk | wc -c",
        want: "1048576",
      },
      {
        name: "http16rtt",
        script:
          'i=0; while [ $i -lt 16 ]; do test "$(wget -T 5 -qO- ' +
          url +
          '/ping)" = ok || exit 1; i=$((i+1)); done; echo $i',
        want: "16",
      },
    ];
  }
  try {
    if (!worker)
      execFileSync("go", ["build", "-o", go, "./tools/perf"], {
        cwd: root,
        env: { ...process.env, CGO_ENABLED: "0", GOWORK: "off" },
        stdio: "inherit",
      });
    workers = { go: await sha256(go), [reference]: await sha256(baseline || sdk) };
    goVersion = goVersionOf(go);
    arch = goVersion.split("/").at(-1);
    workerArch = { go: arch, [reference]: baseline ? goVersionOf(baseline).split("/").at(-1) : nodeArch };
    if (precompiled) {
      const dir = path.join(tmp, "release");
      execFileSync(
        "go",
        ["run", "./cmd/unkernel-precompile", "-boot", "-cache", dir, "--assets-dir", assetsDir],
        {
          cwd: root,
          env: { ...process.env, GOARCH: arch, CGO_ENABLED: "0", GOWORK: "off" },
        },
      );
      for (const entry of readdirSync(dir, {
        recursive: true,
        withFileTypes: true,
      })) {
        if (!entry.isFile()) continue;
        const p = path.join(entry.parentPath, entry.name),
          raw = readFileSync(p);
        release.push({
          name: path.relative(dir, p),
          size: raw.length,
          compressed: gzipSync(raw, { level: 1 }),
        });
      }
      if (!release.length) throw Error("empty release cache");
    }
    // Preheat both workers with the full workload before measuring paired runs.
    for (let round = baseline ? 0 : 1; round <= rounds; round++) {
      for (const state of ["cold", "warm"]) {
        for (const host of round % 2 ? ["go", reference] : [reference, "go"]) {
          const cache = path.join(
            tmp,
            baseline && state === "warm" ? host : host + "-" + round,
          );
          const script = state === "cold" ? [] : jobs;
          const extra = {
            BENCH_ASSETS_DIR: host === "baseline" ? baselineAssets : assetsDir,
            BENCH_BROWSER: browser ?? "",
          };
          if (io) {
            const disk = path.join(
              tmp,
              host + "-" + round + "-" + state + ".img",
            );
            writeFileSync(disk, "");
            truncateSync(disk, 8 << 20);
            extra.BENCH_DISK = disk;
          }
          let install = 0;
          if (precompiled && state === "cold" && host === "go") {
            const started = performance.now();
            for (const f of release) {
              const target = path.join(cache, f.name);
              mkdirSync(path.dirname(target), { recursive: true });
              writeFileSync(target, gunzipSync(f.compressed));
            }
            install = performance.now() - started;
          }
          const result =
            host !== "node"
              ? await measure(
                  host === "go" ? go : path.resolve(baseline),
                  [],
                  { BENCH_CACHE: cache, ...extra },
                  script,
                )
              : await measure(
                  process.execPath,
                  [file, "--node-worker", path.resolve(sdk)],
                  { NODE_COMPILE_CACHE: cache, ...extra },
                  script,
                );
          if (io && state === "warm") {
            const sample = readFileSync(extra.BENCH_DISK).subarray(0, 2 << 20);
            if (
              !sample.equals(
                readFileSync(alpineImage).subarray(0, 2 << 20),
              )
            )
              throw Error("disk write verification failed for " + host);
          }
          if (precompiled && state === "cold") {
            result.install = install;
            result.installAndBoot = install + result.boot;
          }
          if (baseline) {
            const entries = readdirSync(cache, {
              recursive: true,
              withFileTypes: true,
            }).filter((entry) => entry.isFile());
            result.cacheFiles = entries.length;
            result.cacheBytes = entries.reduce(
              (total, f) => total + statSync(path.join(f.parentPath, f.name)).size,
              0,
            );
          }
          if (round) results.push({ round, state, host, ...result });
        }
      }
    }
  } finally {
    if (server) server.close();
    rmSync(tmp, { recursive: true, force: true });
  }
  const ratios = {};
  for (const [state, metric] of [
    ["cold", "boot"],
    ...(precompiled ? [["cold", "installAndBoot"]] : []),
    ["warm", "boot"],
    ...jobs.map((j) => ["warm", j.name]),
    ...(browser ? ["mapped", "ready", "click", "scroll", "clickCommand", "scrollCommand",
      "clickFrame", "scrollFrame"].map((k) => ["warm", k]) : []),
  ]) {
    const ms = (host) =>
      median(
        results
          .filter((r) => r.host === host && r.state === state)
          .map((r) => r[metric]),
      );
    const goMs = ms("go"),
      referenceMs = ms(reference);
    ratios[state + "." + metric] = {
      goMs,
      [reference + "Ms"]: referenceMs,
      ratio: referenceMs ? goMs / referenceMs : null,
    };
  }
  const speedup = io || browser ? undefined : cpuSpeedup(results, reference, cpuJobs.map(j => j.name));
  if (target !== undefined) {
    speedup.target = target;
    speedup.met = speedup.geomean >= target;
    if (!speedup.met) process.exitCode = 1;
  }
  const host = hostArch();
  console.log(
    JSON.stringify(
      {
        suite: browser ?? (io ? "io" : "cpu"),
        ...(precompiled
          ? {
              releaseCache: release.map((f) => ({
                file: f.name,
                bytes: f.size,
                gzipBytes: f.compressed.length,
              })),
            }
          : {}),
        upstream,
        workers,
        kernel,
        baselineKernel,
        ...(browser ? {
          window: alpine,
          script: createHash("sha256").update(jobs[0].script).digest("hex"),
        } : { alpine }),
        platform: process.platform,
        arch,
        hostArch: host,
        workerArch,
        rosetta: process.platform === "darwin" && host === "arm64" && arch === "amd64",
        cpu: os.cpus()[0].model,
        node: process.version,
        go: goVersion,
        rounds,
        memoryMiB: browser ? 2048 : 256,
        cpus: 1,
        results,
        medians: ratios,
        speedup,
      },
      null,
      2,
    ),
  );
  if (
    args.includes("--check") &&
    Object.values(ratios).some((s) => s.goMs > s[reference + "Ms"])
  )
    process.exitCode = 1;
}
if (args[0] === "--node-worker") await nodeWorker(args[1]);
else await compare();
