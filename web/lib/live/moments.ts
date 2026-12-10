// A timeline of one-second "moments" built from the live frames and, for the
// time before the page opened, from the per-route series endpoint. The flow
// canvas draws any moment; the scrubber picks which.

import type {
  BreakerState,
  PolicySnapshot,
  RouteSnapshot,
  RunProgress,
  SeriesPoint,
  StatsFrame,
} from "@/lib/api/types";

export interface RouteMoment {
  count: number;
  errors: number;
  p50_ms: number;
  p95_ms?: number;
  p99_ms: number;
  codes?: RouteSnapshot["codes"];
  stages?: RouteSnapshot["stages"];
  breaker?: BreakerState;
}

export interface Moment {
  /** Start of the second, epoch ms. */
  t: number;
  /** "frame" when built from a live frame (full figures), "series" when backfilled. */
  source: "frame" | "series";
  rulesVersion?: number;
  routes: Record<string, RouteMoment>;
  policy?: PolicySnapshot;
  runs?: RunProgress[];
}

export const MAX_MOMENTS = 900; // 15 minutes

/** The second a frame describes: the one that ended just before it was sent. */
export function frameSecond(frame: StatsFrame): number {
  return Math.floor(Date.parse(frame.time) / 1000) * 1000 - 1000;
}

/** A route's policy figures; only own entries, never inherited members. */
function policyOf(frame: StatsFrame, route: string) {
  const routes = frame.policy?.routes;
  return routes && Object.hasOwn(routes, route) ? routes[route] : undefined;
}

export function momentFromFrame(frame: StatsFrame): Moment {
  // Object.fromEntries defines own properties, so a route labelled
  // "__proto__" stays an ordinary entry.
  const entries: [string, RouteMoment][] = [];
  for (const r of frame.routes) {
    const s = r.second;
    entries.push([
      r.route,
      {
        count: s.count,
        errors: s.errors,
        p50_ms: s.p50_ms,
        p95_ms: s.p95_ms,
        p99_ms: s.p99_ms,
        codes: s.codes,
        stages: s.stages,
        breaker: s.breaker?.state ?? r.minute.breaker?.state ?? policyOf(frame, r.route)?.breaker,
      },
    ]);
  }
  const routes = Object.fromEntries(entries);
  return {
    t: frameSecond(frame),
    source: "frame",
    rulesVersion: frame.rules_version,
    routes,
    policy: frame.policy,
    runs: frame.runs,
  };
}

/** Inserts or replaces a moment, keeping the list sorted and bounded. */
export function upsertMoment(list: Moment[], m: Moment, max = MAX_MOMENTS): Moment[] {
  const out = list.slice();
  let i = out.length;
  while (i > 0 && out[i - 1]!.t > m.t) i--;
  const prev = out[i - 1];
  if (prev && prev.t === m.t) {
    // A live frame wins over a backfilled point of the same second.
    if (prev.source === "frame" && m.source === "series") return list;
    out[i - 1] = m;
  } else {
    out.splice(i, 0, m);
  }
  return out.length > max ? out.slice(out.length - max) : out;
}

/** Merges one route's series points into the timeline (never over live frames). */
export function backfillSeries(
  list: Moment[],
  route: string,
  points: SeriesPoint[],
  max = MAX_MOMENTS,
): Moment[] {
  const byT = new Map(list.map((m) => [m.t, m]));
  for (const p of points) {
    const t = Date.parse(p.time);
    if (!Number.isFinite(t)) continue;
    const existing = byT.get(t);
    if (existing?.source === "frame") continue;
    const m: Moment = existing ?? { t, source: "series", routes: {} };
    m.routes = {
      ...m.routes,
      [route]: {
        count: p.count,
        errors: p.errors,
        p50_ms: p.p50_ms,
        p95_ms: p.p95_ms,
        p99_ms: p.p99_ms,
      },
    };
    byT.set(t, m);
  }
  const out = [...byT.values()].sort((a, b) => a.t - b.t);
  return out.length > max ? out.slice(out.length - max) : out;
}

/** The moment at or just before t (or the latest when t is undefined). */
export function momentAt(list: Moment[], t?: number): Moment | undefined {
  if (list.length === 0) return undefined;
  if (t === undefined) return list[list.length - 1];
  let lo = 0;
  let hi = list.length - 1;
  if (list[0]!.t > t) return list[0];
  while (lo < hi) {
    const mid = (lo + hi + 1) >> 1;
    if (list[mid]!.t <= t) lo = mid;
    else hi = mid - 1;
  }
  return list[lo];
}

/**
 * Smooths a route's per-second count over the moments ending at `end`
 * (inclusive), so band widths do not flicker with one-second noise.
 */
export function smoothedRate(list: Moment[], route: string, endIndex: number, span = 3): number {
  let sum = 0;
  let n = 0;
  for (let i = endIndex; i >= 0 && n < span; i--) {
    const r = list[i]?.routes[route];
    if (r) sum += r.count;
    n++;
  }
  return n ? sum / n : 0;
}

/** Spans of seconds in which a route's breaker was open. */
export function breakerSpans(list: Moment[], route: string): { from: number; to: number }[] {
  const spans: { from: number; to: number }[] = [];
  let open: number | undefined;
  for (const m of list) {
    const st = m.routes[route]?.breaker;
    if (st === "open" && open === undefined) open = m.t;
    if (st !== "open" && open !== undefined) {
      spans.push({ from: open, to: m.t });
      open = undefined;
    }
  }
  const last = list[list.length - 1];
  if (open !== undefined && last) spans.push({ from: open, to: last.t + 1000 });
  return spans;
}

/** Seconds at which the rules version changed, with the new version. */
export function versionChanges(list: Moment[]): { t: number; version: number }[] {
  const out: { t: number; version: number }[] = [];
  let prev: number | undefined;
  for (const m of list) {
    if (m.rulesVersion === undefined) continue;
    if (prev !== undefined && m.rulesVersion !== prev)
      out.push({ t: m.t, version: m.rulesVersion });
    prev = m.rulesVersion;
  }
  return out;
}
