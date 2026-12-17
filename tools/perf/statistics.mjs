export function median(values) {
  values.sort((a, b) => a - b);
  const middle = Math.floor(values.length / 2);
  return (values[middle] + values[values.length - 1 - middle]) / 2;
}

// Resample entire pairs so all metrics retain their round and host ordering.
export function cpuSpeedup(results, reference, metrics) {
  const pairs = new Map();
  for (const row of results) {
    if (row.state !== "warm") continue;
    if (!pairs.has(row.round)) pairs.set(row.round, {});
    const pair = pairs.get(row.round);
    if (pair[row.host]) throw Error("duplicate sample in round " + row.round);
    pair[row.host] = row;
  }
  const rounds = [...pairs.values()];
  for (const pair of rounds) {
    for (const host of ["go", reference]) {
      for (const metric of metrics) {
        const value = pair[host]?.[metric];
        if (!Number.isFinite(value) || value <= 0)
          throw Error("missing or invalid timing for " + host + " " + metric);
      }
    }
  }
  function speed(sample) {
    let sum = 0;
    for (const metric of metrics) {
      const ms = (host) => median(sample.map((p) => p[host][metric]));
      sum += Math.log(ms(reference) / ms("go"));
    }
    return Math.exp(sum / metrics.length);
  }
  if (!rounds.length) throw Error("no CPU timing pairs");
  const geomean = speed(rounds);
  if (rounds.length === 1) return { geomean };
  // A deterministic bootstrap keeps reports reproducible from the raw timings.
  let seed = 19;
  const estimates = [];
  for (let i = 0; i < 10000; i++) {
    const sample = rounds.map(() => {
      seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0;
      return rounds[Math.floor((seed / 2 ** 32) * rounds.length)];
    });
    estimates.push(speed(sample));
  }
  estimates.sort((a, b) => a - b);
  return { geomean, ci95: [estimates[249], estimates[9749]] };
}

// Guest monotonic time keeps both SDKs on the same compositor-side milestones.
export function browserTimings(events) {
  const rows = (events ?? "").split("\n");
  const names = ["start", "mapped", "ready", "click", "clickSent", "clicked", "scrollSent", "scrolled"];
  let previous = -1;
  const [start, mapped, ready, click, clickSent, clicked, scrollSent, scrolled] = names.map((name, i) => {
    const [tag, value] = (rows[i] ?? "").split(" ");
    const ms = Math.round(Number(value) * 1000);
    // /proc/uptime has 10 ms resolution. A command can finish in one tick.
    if (tag !== name || !value || !Number.isSafeInteger(ms) || ms < 0 || ms < previous)
      throw Error(`missing or invalid browser event ${name}: ${events}`);
    previous = ms;
    return ms;
  });
  const frames = /^frames (\d+) (\d+)$/.exec(rows[names.length]);
  if (!frames || mapped === start || clicked === click || scrolled === clicked)
    throw Error(`missing or invalid browser event interval: ${events}`);
  return {
    mapped: mapped - start,
    ready: ready - start,
    click: clicked - click,
    scroll: scrolled - clicked,
    clickCommand: clickSent - click,
    scrollCommand: scrollSent - clicked,
    clickFrame: Number(frames[1]),
    scrollFrame: Number(frames[2]),
  };
}
