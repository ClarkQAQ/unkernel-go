import assert from "node:assert/strict";
import test from "node:test";
import { cpuSpeedup, browserTimings, median } from "./statistics.mjs";

test("geometric speedup uses warm medians, not boot or a sum of times", () => {
  const rows = [
    { host: "go", state: "cold", boot: 100 },
    { host: "baseline", state: "cold", boot: 1 },
  ];
  for (const round of [1, 2, 3]) {
    rows.push(
      { host: "go", state: "warm", round, fast: round, slow: 100 * round },
      { host: "baseline", state: "warm", round, fast: 8 * round, slow: 50 * round },
    );
  }
  const value = cpuSpeedup(rows.reverse(), "baseline", ["fast", "slow"]);
  for (const n of [value.geomean, ...value.ci95])
    assert.ok(Math.abs(n - 2) < 1e-12);
  assert.equal(median([9, 3, 4, 8]), 6);
});

test("missing, duplicated or invalid measurements cannot pass", () => {
  const sample = { state: "warm", round: 1, host: "go", sort: 1 };
  const reference = { ...sample, host: "baseline" };
  const score = (...rows) => cpuSpeedup(rows, "baseline", ["sort"]);
  assert.throws(() => score(sample), /missing/);
  assert.throws(() => score(sample, reference, sample), /duplicate/);
  assert.throws(() => score(sample, { ...reference, sort: 0 }), /invalid/);
  assert.deepEqual(score(sample, reference), { geomean: 1 });
});

test("browser benchmark separates commands and in-page timing from the full round trip", () => {
  const log = "start 0.50\nmapped 24.18\nready 29.47\nclick 29.86\nclickSent 29.99\n" +
    "clicked 30.14\nscrollSent 30.38\nscrolled 30.86\nframes 37 0";
  assert.deepEqual(browserTimings(log), {
    mapped: 23680, ready: 28970, click: 280, scroll: 720,
    clickCommand: 130, scrollCommand: 240, clickFrame: 37, scrollFrame: 0,
  });
  assert.equal(browserTimings(log.replace("30.38", "30.14")).scrollCommand, 0);
  for (const sample of [undefined, log.replace("ready", "clicked"), log.slice(0, -5),
    log.replace("30.14", "29.7"), log.replace("frames 37", "frames NaN")])
    assert.throws(() => browserTimings(sample), /invalid browser event/);
});
