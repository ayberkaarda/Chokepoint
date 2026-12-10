// Shapes live figures into the flow canvas model: one lane per route through
// router → rate limiter → circuit breaker → fault injector → upstream pools,
// with what each stage stops (drains) and holds (sidings).
//
// Sources, best first: stage counts in the stats frames (when the engine
// sends them), the dashboard's Prometheus-derived policy figures, and for
// faults without measurements the rule's own probability (an estimate,
// flagged as such).

import type { BreakerState, PolicySnapshot, RouteRule, RuleSet, StatsFrame } from "@/lib/api/types";
import type { Moment } from "@/lib/live/moments";

export type StageId = "router" | "limiter" | "breaker" | "faults" | "upstream";

export const STAGES: { id: StageId; name: string; x: number }[] = [
  { id: "router", name: "Router", x: 190 },
  { id: "limiter", name: "Rate limiter", x: 350 },
  { id: "breaker", name: "Circuit breaker", x: 510 },
  { id: "faults", name: "Fault injector", x: 670 },
  { id: "upstream", name: "Upstream pools", x: 910 },
];

export const BAND_START = 100;
export const UPSTREAM_X = 822;
export const UPSTREAM_W = 176;
export const SINK_W = 120;

export interface LaneFigures {
  in: number;
  limited: number;
  shed: number;
  held: number;
  injected: number;
  dropped: number;
  /** Reaches the upstream (probes only while the breaker is open). */
  out: number;
  errors: number;
  p50: number;
  p95?: number;
  p99: number;
  /** True when fault figures are expected values from the rule, not measured. */
  faultsEstimated: boolean;
}

export interface Lane extends LaneFigures {
  route: string;
  upstream: string;
  rule?: RouteRule;
  breaker?: BreakerState;
  /** Centre line of the band. */
  y: number;
  /** Band widths (px) on each segment: in, after limiter, after breaker, after faults. */
  w: [number, number, number, number];
  heldW: number;
  delayMs?: number;
  open: boolean;
}

export interface Drain {
  route: string;
  stage: "limiter" | "breaker" | "faults";
  rps: number;
  width: number;
  path: string;
  tone: "waiting" | "failed";
}

export interface Sink {
  stage: "limiter" | "breaker" | "faults";
  x: number;
  rps: number;
  tone: "waiting" | "failed";
  label: string;
}

export interface UpstreamBox {
  name: string;
  y: number;
  rps: number;
  p99?: number;
  errorRate: number;
  health: "ok" | "failed" | "idle";
  line: string;
  routes: string[];
}

export interface FlowModel {
  lanes: Lane[];
  drains: Drain[];
  sinks: Sink[];
  upstreams: UpstreamBox[];
  idleRoutes: string[];
  totals: { in: number; out: number; stopped: number };
  stationBottom: number;
  sinkY: number;
  height: number;
  scale: number;
  policySource: PolicySnapshot["source"];
}

const MIN_W = 3;

export function bandWidth(rps: number, scale: number): number {
  if (rps <= 0) return 0;
  return Math.max(MIN_W, rps * scale);
}

/** The canvas scale: 0.09 px per rps, reduced so the widest band stays ≤ 64 px. */
export function flowScale(maxRps: number): number {
  return maxRps > 0 ? Math.min(0.09, 64 / maxRps) : 0.09;
}

/** Finds the rule of a route label (its path prefix; the last match wins like the router's longest prefix). */
export function ruleFor(rules: RuleSet | undefined, route: string): RouteRule | undefined {
  return rules?.routes.find((r) => r.match.path_prefix === route);
}

function sumOver(
  moments: Moment[],
  end: number,
  span: number,
  fn: (m: Moment) => number | undefined,
) {
  let sum = 0;
  let n = 0;
  for (let i = end; i >= 0 && n < span; i--, n++) sum += fn(moments[i]!) ?? 0;
  return n ? sum / n : 0;
}

/**
 * Figures of one route at moment index `end`, smoothed over `span` seconds.
 */
export function laneFigures(
  moments: Moment[],
  end: number,
  route: string,
  rule: RouteRule | undefined,
  policy: PolicySnapshot | undefined,
  span = 3,
): LaneFigures & { breaker?: BreakerState } {
  const m = moments[end];
  const r = m?.routes[route];
  const inRps = sumOver(moments, end, span, (x) => x.routes[route]?.count);
  const errors = sumOver(moments, end, span, (x) => x.routes[route]?.errors);
  const pol = policy?.routes[route];
  const breaker = r?.breaker ?? pol?.breaker;

  const stageLimited = r?.stages?.limited;
  const limited = Math.min(
    inRps,
    stageLimited !== undefined
      ? sumOver(moments, end, span, (x) => x.routes[route]?.stages?.limited)
      : rule?.rate_limit
        ? (pol?.limited_rps ?? 0)
        : 0,
  );

  const measuredFaults = r?.stages?.faults ?? pol?.faults_rps;
  const faults = rule?.faults ?? [];
  let held = 0;
  let injected = 0;
  let dropped = 0;
  let faultsEstimated = false;

  let shed = 0;
  if (r?.stages?.shed !== undefined) {
    shed = sumOver(moments, end, span, (x) => x.routes[route]?.stages?.shed);
  } else if (breaker === "open") {
    // While open the upstream sees probes only and faults do not run, so
    // the route's 5xx answers are the breaker's.
    shed = errors;
  } else if (breaker === "half_open") {
    shed = Math.max(0, errors - (measuredFaults?.status ?? 0));
  }
  shed = Math.min(shed, Math.max(0, inRps - limited));
  const passed = Math.max(0, inRps - limited - shed);

  if (breaker !== "open") {
    if (measuredFaults) {
      held = measuredFaults.delay ?? 0;
      injected = measuredFaults.status ?? 0;
      dropped = measuredFaults.drop ?? 0;
    } else if (faults.length) {
      faultsEstimated = true;
      let left = passed;
      for (const f of faults) {
        const p = Math.min(1, Math.max(0, f.probability));
        if (f.type === "delay") held += left * p;
        if (f.type === "status") {
          injected += left * p;
          left -= left * p;
        }
        if (f.type === "drop") {
          dropped += left * p;
          left -= left * p;
        }
      }
    }
  }
  held = Math.min(held, passed);
  injected = Math.min(injected, passed);
  dropped = Math.min(dropped, Math.max(0, passed - injected));
  const out = Math.max(0, passed - injected - dropped);
  return {
    in: inRps,
    limited,
    shed,
    held,
    injected,
    dropped,
    out,
    errors,
    p50: r?.p50_ms ?? 0,
    p95: r?.p95_ms,
    p99: r?.p99_ms ?? 0,
    faultsEstimated,
    breaker,
  };
}

function drainPath(x: number, y: number, x2: number, y2: number): string {
  const d = y2 - y;
  return `M${x.toFixed(1)} ${y.toFixed(1)} C${x.toFixed(1)} ${(y + 0.55 * d).toFixed(1)}, ${x2.toFixed(1)} ${(y2 - 0.45 * d).toFixed(1)}, ${x2.toFixed(1)} ${y2.toFixed(1)}`;
}

export interface BuildInput {
  moments: Moment[];
  /** Index of the moment to draw. */
  index: number;
  rules?: RuleSet;
  /** Minute snapshots (latest frame) for lane order and upstream p99. */
  latest?: StatsFrame;
  maxLanes?: number;
}

export function buildFlow({ moments, index, rules, latest, maxLanes = 5 }: BuildInput): FlowModel {
  const m = moments[index];
  const policy = m?.policy ?? latest?.policy;
  const minute = new Map((latest?.routes ?? []).map((r) => [r.route, r.minute]));

  // Routes with traffic, by rate (minute figures keep the order stable).
  const known = new Set<string>([...Object.keys(m?.routes ?? {}), ...minute.keys()]);
  const ranked = [...known]
    .map((route) => ({
      route,
      rate: minute.get(route)?.rps ?? 0,
      now: m?.routes[route]?.count ?? 0,
    }))
    // A lane needs traffic in the last few seconds; a route quiet since (say,
    // a finished load run) is listed as idle even if its minute is not empty.
    .filter((r) => sumOver(moments, index, 3, (x) => x.routes[r.route]?.count) > 0)
    .sort((a, b) => b.rate - a.rate || b.now - a.now || a.route.localeCompare(b.route));
  const shown = ranked.slice(0, maxLanes);
  const ruleRoutes = (rules?.routes ?? []).map((r) => r.match.path_prefix);
  const idleRoutes = [...new Set([...ruleRoutes, ...known])].filter(
    (r) => !shown.some((s) => s.route === r) && r !== "unmatched",
  );

  const figs = shown.map((s) => {
    const rule = ruleFor(rules, s.route);
    return { route: s.route, rule, f: laneFigures(moments, index, s.route, rule, policy) };
  });
  const scale = flowScale(Math.max(0, ...figs.map((x) => x.f.in)));

  // Lane positions: stacked under the station labels with room for sidings.
  const lanes: Lane[] = [];
  let y = 0;
  figs.forEach(({ route, rule, f }, i) => {
    const w0 = bandWidth(f.in, scale);
    const w1 = bandWidth(f.in - f.limited, scale);
    const open = f.breaker === "open";
    const w2 = open ? 0 : bandWidth(f.in - f.limited - f.shed, scale);
    const w3 = open ? 0 : bandWidth(f.out, scale);
    const delayRule = rule?.faults?.find((x) => x.type === "delay");
    const siding = f.held > 0 && !!delayRule;
    const prev = lanes[i - 1];
    if (!prev) y = 140 + w0 / 2 + (siding ? 30 : 0);
    else y = prev.y + prev.w[0] / 2 + w0 / 2 + (siding ? 82 : 56);
    lanes.push({
      ...f,
      route,
      rule,
      upstream: rule?.upstream ?? "?",
      breaker: f.breaker,
      y,
      w: [w0, w1, w2, w3],
      heldW: siding ? bandWidth(f.held, scale) : 0,
      delayMs: delayRule?.ms,
      open,
    });
  });

  const lastLane = lanes[lanes.length - 1];
  const lanesBottom = lastLane ? lastLane.y + lastLane.w[0] / 2 : 200;

  // Upstream boxes: one per upstream, at the mean y of its lanes; idle ones below.
  const ups = new Map<string, Lane[]>();
  for (const l of lanes) ups.set(l.upstream, [...(ups.get(l.upstream) ?? []), l]);
  const upstreams: UpstreamBox[] = [];
  for (const [name, ls] of ups) {
    const rps = ls.reduce((a, l) => a + l.out, 0);
    const upErrors = ls.reduce((a, l) => a + Math.max(0, l.errors - l.shed - l.injected), 0);
    const errorRate = rps > 0 ? Math.min(1, upErrors / rps) : 0;
    const anyOpen = ls.some((l) => l.open);
    const p99 = Math.max(...ls.map((l) => minute.get(l.route)?.p99_ms ?? l.p99));
    const health = anyOpen || errorRate > 0.1 ? "failed" : rps > 0 ? "ok" : "idle";
    const line =
      health === "failed" && errorRate > 0
        ? `${Math.round(errorRate * 100)}% errors, failing`
        : anyOpen
          ? "breaker open, probes only"
          : rps > 0
            ? `p99 ${fmtMs(p99)}, ${fmtRps(rps)} rps`
            : "idle";
    upstreams.push({
      name,
      y: ls.reduce((a, l) => a + l.y, 0) / ls.length,
      rps,
      p99,
      errorRate,
      health,
      line,
      routes: ls.map((l) => l.route),
    });
  }
  // Keep boxes 60 px apart.
  upstreams.sort((a, b) => a.y - b.y);
  for (let i = 1; i < upstreams.length; i++) {
    if (upstreams[i]!.y - upstreams[i - 1]!.y < 60) upstreams[i]!.y = upstreams[i - 1]!.y + 60;
  }
  const declared = Object.keys(rules?.upstreams ?? {});
  let idleY = Math.max(lanesBottom, upstreams[upstreams.length - 1]?.y ?? 0) + 66;
  for (const name of declared) {
    if (ups.has(name)) continue;
    upstreams.push({
      name,
      y: idleY,
      rps: 0,
      errorRate: 0,
      health: "idle",
      line: "idle",
      routes: [],
    });
    idleY += 60;
    if (upstreams.length >= 7) break;
  }

  const stationBottom = lanesBottom + 26;
  const lastBox = upstreams[upstreams.length - 1];
  const sinkY = Math.max(stationBottom + 84, (lastBox ? lastBox.y + 26 : 0) - 10);

  // Drains and sinks.
  const drains: Drain[] = [];
  const stageX = (id: StageId) => STAGES.find((s) => s.id === id)!.x;
  const sinkTotals = { limiter: 0, breaker: 0, faults: 0 };
  for (const l of lanes) {
    const items: [Drain["stage"], number, Drain["tone"], number][] = [
      ["limiter", l.limited, "waiting", l.w[0]],
      ["breaker", l.shed, "failed", l.w[1]],
      ["faults", l.injected + l.dropped, "failed", l.w[2]],
    ];
    for (const [stage, rps, tone, bw] of items) {
      if (rps < 0.05) continue;
      sinkTotals[stage] += rps;
      const sx = stageX(stage);
      const width = bandWidth(rps, scale);
      const x = sx + 11 + width / 2 + 2;
      const yStart = l.y + bw / 2 - width / 2;
      drains.push({
        route: l.route,
        stage,
        rps,
        width,
        tone,
        path: drainPath(x, yStart, sx + 40, sinkY),
      });
    }
  }
  const sinks: Sink[] = [];
  if (sinkTotals.limiter > 0.05)
    sinks.push({
      stage: "limiter",
      x: 390,
      rps: sinkTotals.limiter,
      tone: "waiting",
      label: "429 rate limited",
    });
  if (sinkTotals.breaker > 0.05)
    sinks.push({
      stage: "breaker",
      x: 550,
      rps: sinkTotals.breaker,
      tone: "failed",
      label: "503 shed by breaker",
    });
  if (sinkTotals.faults > 0.05) {
    const version = m?.rulesVersion ?? latest?.rules_version;
    sinks.push({
      stage: "faults",
      x: 710,
      rps: sinkTotals.faults,
      tone: "failed",
      label: version !== undefined ? `injected by v${version}` : "injected",
    });
  }

  const totalIn = lanes.reduce((a, l) => a + l.in, 0);
  const totalOut = lanes.reduce((a, l) => a + l.out, 0);
  return {
    lanes,
    drains,
    sinks,
    upstreams,
    idleRoutes,
    totals: { in: totalIn, out: totalOut, stopped: Math.max(0, totalIn - totalOut) },
    stationBottom,
    sinkY,
    height: sinkY + 70,
    scale,
    policySource: r0(policy?.source),
  };
}

function r0(s: PolicySnapshot["source"] | undefined): PolicySnapshot["source"] {
  return s ?? "none";
}

function fmtMs(v: number): string {
  if (!Number.isFinite(v) || v <= 0) return "–";
  if (v >= 1000) return `${(v / 1000).toFixed(2)} s`;
  if (v >= 10) return `${Math.round(v)} ms`;
  return `${v.toFixed(1)} ms`;
}

function fmtRps(v: number): string {
  return v >= 10 ? String(Math.round(v)) : v.toFixed(1);
}
