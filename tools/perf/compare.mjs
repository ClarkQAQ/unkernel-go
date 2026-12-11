// Run from the checkout with a locally installed, matching upstream Node SDK.
import { createHash } from "node:crypto";
import { spawn, execFileSync } from "node:child_process";
import {
  mkdtempSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
  truncateSync,
} from "node:fs";
import os from "node:os";
import { gzipSync, gunzipSync } from "node:zlib";
import { createServer } from "node:http";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { createInterface } from "node:readline";

const file = fileURLToPath(import.meta.url);
const root = path.resolve(path.dirname(file), "../..");
const args = process.argv.slice(2);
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
  const vm = await createKernel({
    kernel: path.join(process.env.BENCH_ASSETS_DIR, "unkernel.wasm"),
    distro: path.join(process.env.BENCH_ASSETS_DIR, "alpine.erofs"),
    memoryMiB: 256,
    cpus: 1,
    ...(process.env.BENCH_DISK
      ? {
          disks: [{ kind: "file", path: process.env.BENCH_DISK }],
          net: { kind: "net", backend: { kind: "direct" }, hostLoopback: true },
        }
      : {}),
  });
  const run = async (script) => {
    const r = await vm.exec("/bin/sh", ["-c", script], { user: "root" });
    if (r.exitCode !== 0) throw Error(`guest exit ${r.exitCode}: ${r.stderr}`);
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
      if (actual !== w.want)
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
  return { boot, ...values };
}

async function compare() {
  const value = (key, fallback) =>
    args.includes(key) ? args[args.indexOf(key) + 1] : fallback;
  const sdk = value("--sdk"),
    rounds = Number(value("--rounds", 5));
  if (!sdk || !Number.isSafeInteger(rounds) || rounds < 1)
    throw Error(
      "usage: node tools/perf/compare.mjs --sdk /path/to/unkernel/dist/node.mjs [--assets-dir PATH] [--rounds 5] [--worker PATH] [--io] [--precompiled] [--check]",
    );
  const upstream = JSON.parse(
    readFileSync(path.resolve(path.dirname(sdk), "../package.json"), "utf8"),
  ).version;
  if (upstream !== "0.3.0-261208-e33fa0c")
    throw Error("expected SDK 0.3.0-261208-e33fa0c");
  const sha256 = (f) =>
    createHash("sha256").update(readFileSync(f)).digest("hex");
  const assetsDir = path.resolve(value("--assets-dir", path.join(root, "dist/assets")));
  const alpineImage = path.join(assetsDir, "alpine.erofs");
  const kernel = sha256(path.join(assetsDir, "unkernel.wasm"));
  const alpine = sha256(alpineImage);
  if (kernel !== sha256(path.join(path.dirname(sdk), "unkernel.wasm")))
    throw Error("the two SDKs have different kernels");
  const tmp = mkdtempSync(path.join(os.tmpdir(), "unkernel-perf-"));
  const worker = value("--worker");
  const go = worker
    ? path.resolve(worker)
    : path.join(tmp, process.platform === "win32" ? "worker.exe" : "worker");
  const results = [];
  let jobs = cpuJobs,
    server;
  const io = args.includes("--io");
  const precompiled = args.includes("--precompiled");
  let release = [];
  let goVersion;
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
        env: { ...process.env, CGO_ENABLED: "0" },
        stdio: "inherit",
      });
    goVersion = execFileSync(go, ["--version"], { encoding: "utf8" }).trim();
    if (precompiled) {
      const dir = path.join(tmp, "release");
      execFileSync(
        "go",
        ["run", "./cmd/unkernel-precompile", "-boot", "-cache", dir, "--assets-dir", assetsDir],
        {
          cwd: root,
          env: { ...process.env, CGO_ENABLED: "0" },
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
    for (let round = 1; round <= rounds; round++) {
      for (const state of ["cold", "warm"]) {
        for (const host of round % 2 ? ["go", "node"] : ["node", "go"]) {
          const cache = path.join(tmp, host + "-" + round);
          const script = state === "cold" ? [] : jobs;
          const extra = { BENCH_ASSETS_DIR: assetsDir };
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
            host === "go"
              ? await measure(go, [], { BENCH_CACHE: cache, ...extra }, script)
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
          results.push({ round, state, host, ...result });
        }
      }
    }
  } finally {
    if (server) server.close();
    rmSync(tmp, { recursive: true, force: true });
  }
  const median = (a) => {
    a.sort((l, r) => l - r);
    return (
      (a[Math.floor((a.length - 1) / 2)] + a[Math.floor(a.length / 2)]) / 2
    );
  };
  const ratios = {};
  for (const [state, metric] of [
    ["cold", "boot"],
    ...(precompiled ? [["cold", "installAndBoot"]] : []),
    ["warm", "boot"],
    ...jobs.map((j) => ["warm", j.name]),
  ]) {
    const ms = (host) =>
      median(
        results
          .filter((r) => r.host === host && r.state === state)
          .map((r) => r[metric]),
      );
    const goMs = ms("go"),
      nodeMs = ms("node");
    ratios[state + "." + metric] = { goMs, nodeMs, ratio: goMs / nodeMs };
  }
  console.log(
    JSON.stringify(
      {
        suite: io ? "io" : "cpu",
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
        kernel,
        alpine,
        platform: process.platform,
        arch: process.arch,
        cpu: os.cpus()[0].model,
        node: process.version,
        go: goVersion,
        rounds,
        memoryMiB: 256,
        cpus: 1,
        results,
        medians: ratios,
      },
      null,
      2,
    ),
  );
  if (
    args.includes("--check") &&
    Object.values(ratios).some((s) => s.ratio > 1)
  )
    process.exitCode = 1;
}
if (args[0] === "--node-worker") await nodeWorker(args[1]);
else await compare();
