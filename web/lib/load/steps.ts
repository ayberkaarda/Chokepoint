// "Steps around the break": the run's seconds grouped into rows, by stage and
// step for stepped runs, or into round offered-rate bins for linear ramps.

import type { RunPoint, RunReport } from "@/lib/api/types";

export interface StepRow {
  key: string;
  /** Offered rate of the row: the step's rate, or the bin's lower bound. */
  offered: number;
  /** Mean answers per second in the row. */
  achieved: number;
  /** Worst per-second p95 and p99 of the row. */
  p95?: number;
  p99?: number;
  /** Errors over responses plus missed sends. */
  errorRate: number;
  fromT: number;
  toT: number;
  overSlo: boolean;
}

/** 1, 2, 2.5 or 5 × 10^n at or above v. */
export function roundStep(v: number): number {
  if (!(v > 0)) return 1;
  const p = 10 ** Math.floor(Math.log10(v));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v - 1e-9) return m * p;
  return 10 * p;
}

function aggregate(key: string, offered: number, points: RunPoint[], slo?: number): StepRow {
  let errs = 0;
  let total = 0;
  let p95: number | undefined;
  let p99: number | undefined;
  for (const p of points) {
    errs += p.error_rate * (p.responses + p.missed);
    total += p.responses + p.missed;
    if (p.responses > 0) {
      p95 = Math.max(p95 ?? 0, p.latency_ms.p95);
      p99 = Math.max(p99 ?? 0, p.latency_ms.p99);
    }
  }
  return {
    key,
    offered,
    achieved: points.reduce((a, p) => a + p.achieved_rps, 0) / Math.max(1, points.length),
    p95,
    p99,
    errorRate: total > 0 ? errs / total : 0,
    fromT: points[0]?.t ?? 0,
    toT: points[points.length - 1]?.t ?? 0,
    overSlo: slo !== undefined && p99 !== undefined && p99 > slo,
  };
}

/** Rows for every second of the run with load (seconds after the plan carry only late answers). */
export function stepRows(r: RunReport): StepRow[] {
  const slo = r.slo?.latency_ms;
  const series = (r.series ?? []).filter((p) => p.offered > 0);
  if (series.length === 0) return [];
  const phases = r.stages ?? [];
  const stepped = phases.length >= 3 && phases.length <= 60;
  if (stepped) {
    return phases.flatMap((ph) => {
      const pts = series.filter((p) => p.stage === ph.stage && p.step === ph.step);
      if (pts.length === 0) return [];
      const offered =
        ph.model === "open"
          ? (ph.rate ?? pts[0]!.offered)
          : pts.reduce((a, p) => a + p.offered, 0) / pts.length;
      return [aggregate(`${ph.stage}.${ph.step}`, Math.round(offered), pts, slo)];
    });
  }
  const max = Math.max(...series.map((p) => p.offered));
  const width = roundStep(max / 32);
  const bins = new Map<number, RunPoint[]>();
  for (const p of series) {
    const lo = Math.floor(p.offered / width) * width;
    const list = bins.get(lo) ?? [];
    list.push(p);
    bins.set(lo, list);
  }
  return [...bins.entries()]
    .sort((a, b) => a[0] - b[0])
    .map(([lo, pts]) => aggregate(`bin-${lo}`, lo, pts, slo));
}

/** Index of the row containing second t (or the nearest one). */
export function rowIndexAt(rows: StepRow[], t: number | undefined): number {
  if (rows.length === 0 || t === undefined) return -1;
  let best = 0;
  let dist = Infinity;
  rows.forEach((row, i) => {
    const d = t < row.fromT ? row.fromT - t : t > row.toT ? t - row.toT : 0;
    if (d < dist) {
      dist = d;
      best = i;
    }
  });
  return best;
}

/** `radius` rows either side of the centre row, clamped to the list. */
export function around(rows: StepRow[], centre: number, radius = 3): StepRow[] {
  if (centre < 0) return rows.slice(Math.max(0, rows.length - (2 * radius + 1)));
  const from = Math.max(0, Math.min(centre - radius, rows.length - (2 * radius + 1)));
  return rows.slice(from, from + 2 * radius + 1);
}
