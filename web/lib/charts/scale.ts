// Small scale and path helpers for the inline SVG charts.

export type Scale = ((v: number) => number) & { domain: [number, number]; range: [number, number] };

export function linear(domain: [number, number], range: [number, number]): Scale {
  const [d0, d1] = domain;
  const [r0, r1] = range;
  const k = d1 === d0 ? 0 : (r1 - r0) / (d1 - d0);
  const f = ((v: number) => r0 + (v - d0) * k) as Scale;
  f.domain = domain;
  f.range = range;
  return f;
}

/** Log10 scale; values at or below zero are clamped to the domain start. */
export function log(domain: [number, number], range: [number, number]): Scale {
  const l0 = Math.log10(Math.max(domain[0], 1e-9));
  const l1 = Math.log10(Math.max(domain[1], domain[0] * 1.0001, 1e-9));
  const [r0, r1] = range;
  const f = ((v: number) => {
    const lv = Math.log10(Math.max(v, domain[0]));
    return r0 + ((lv - l0) / (l1 - l0 || 1)) * (r1 - r0);
  }) as Scale;
  f.domain = domain;
  f.range = range;
  return f;
}

/** "Nice" upper bound for a linear axis: 1, 2, 2.5, 5 × 10^n. */
export function niceMax(v: number): number {
  if (!(v > 0)) return 1;
  const p = 10 ** Math.floor(Math.log10(v));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
  return 10 * p;
}

export function linearTicks(max: number, count = 4): number[] {
  const step = niceMax(max / count);
  const out: number[] = [];
  for (let v = 0; v <= max + 1e-9; v += step) out.push(Math.round(v * 1000) / 1000);
  return out;
}

/** Decade ticks (1, 10, 100, 1000 ms …) inside a log domain. */
export function logTicks(domain: [number, number]): number[] {
  const out: number[] = [];
  for (let e = Math.floor(Math.log10(domain[0])); e <= Math.ceil(Math.log10(domain[1])); e++) {
    const v = 10 ** e;
    if (v >= domain[0] * 0.999 && v <= domain[1] * 1.001) out.push(v);
  }
  return out;
}

/** Log domain covering the values, padded to whole decades where cheap. */
export function logDomain(values: number[], floor = 1, minDecades = 2): [number, number] {
  const pos = values.filter((v) => v > 0 && Number.isFinite(v));
  if (pos.length === 0) return [floor, floor * 10 ** minDecades];
  let lo = 10 ** Math.floor(Math.log10(Math.min(...pos)));
  let hi = 10 ** Math.ceil(Math.log10(Math.max(...pos) * 1.05));
  lo = Math.max(lo, floor / 1000);
  while (Math.log10(hi) - Math.log10(lo) < minDecades) hi *= 10;
  return [lo, hi];
}

/** Polyline path through points; undefined y values break the line. */
export function linePath(points: { x: number; y: number | undefined }[]): string {
  let d = "";
  let pen = false;
  for (const p of points) {
    if (p.y === undefined || !Number.isFinite(p.y)) {
      pen = false;
      continue;
    }
    d += `${pen ? "L" : "M"}${p.x.toFixed(1)} ${p.y.toFixed(1)}`;
    pen = true;
  }
  return d;
}

/** "10 ms", "100 ms", "1 s" for axis labels. */
export function msTick(v: number): string {
  if (v >= 1000) return `${+(v / 1000).toFixed(1)} s`;
  if (v >= 1) return `${+v.toFixed(0)} ms`;
  return `${+v.toPrecision(1)} ms`;
}

export interface HistBin {
  lo: number;
  hi: number;
  count: number;
}

/**
 * Re-bins the API's coarse latency buckets (each counts latencies below le_ms
 * and at or above the previous bound) into `bins` equal log-width bins over
 * [lo, hi], spreading each bucket's count over the bins it overlaps
 * (log-uniformly).
 */
export function rebinLog(
  buckets: { le_ms: number; count: number }[],
  lo: number,
  hi: number,
  bins = 48,
): HistBin[] {
  const out: HistBin[] = [];
  const llo = Math.log10(lo);
  const lhi = Math.log10(hi);
  const w = (lhi - llo) / bins;
  for (let i = 0; i < bins; i++)
    out.push({ lo: 10 ** (llo + i * w), hi: 10 ** (llo + (i + 1) * w), count: 0 });
  let prev = 0;
  for (const b of buckets) {
    // Empty buckets are left out of the API's list, so a bucket's samples sit
    // near its upper bound, not across the gap to the previous one listed
    // (merged buckets are at most a few tens of percent wide).
    const bLo = Math.max(prev, b.le_ms / 1.25);
    const bHi = Math.max(b.le_ms, bLo * 1.000001);
    prev = b.le_ms;
    if (b.count <= 0) continue;
    const a = Math.log10(bLo);
    const z = Math.log10(bHi);
    const span = z - a || 1e-9;
    if (z <= llo) {
      out[0]!.count += b.count;
      continue;
    }
    if (a >= lhi) {
      out[bins - 1]!.count += b.count;
      continue;
    }
    for (let i = 0; i < bins; i++) {
      const s0 = llo + i * w;
      const s1 = s0 + w;
      const overlap = Math.min(z, s1) - Math.max(a, s0);
      if (overlap > 0) out[i]!.count += (b.count * overlap) / span;
    }
    // Parts outside the range land in the edge bins.
    if (a < llo) out[0]!.count += (b.count * (llo - a)) / span;
    if (z > lhi) out[bins - 1]!.count += (b.count * (z - lhi)) / span;
  }
  return out;
}

/** Percentile (0–100) from cumulative buckets, interpolated log-linearly. */
export function bucketPercentile(
  buckets: { le_ms: number; count: number }[],
  p: number,
): number | undefined {
  const total = buckets.reduce((a, b) => a + b.count, 0);
  if (total === 0) return undefined;
  const want = (p / 100) * total;
  let acc = 0;
  let prev = 0;
  for (const b of buckets) {
    if (acc + b.count >= want) {
      const f = b.count ? (want - acc) / b.count : 1;
      const lo = Math.max(prev, b.le_ms / 2);
      return lo * (b.le_ms / lo) ** f;
    }
    acc += b.count;
    prev = b.le_ms;
  }
  return buckets[buckets.length - 1]?.le_ms;
}

/** Sums bucket lists keyed by their bound (bounds come from one scheme). */
export function mergeBuckets(
  lists: { le_ms: number; count: number }[][],
): { le_ms: number; count: number }[] {
  const m = new Map<number, number>();
  for (const l of lists) for (const b of l) m.set(b.le_ms, (m.get(b.le_ms) ?? 0) + b.count);
  return [...m.entries()].sort((a, b) => a[0] - b[0]).map(([le_ms, count]) => ({ le_ms, count }));
}
