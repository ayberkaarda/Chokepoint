// Data shaping for the route detail screen.

import type { RouteRule, RouteSnapshot, RuleSet, RulesVersion } from "@/lib/api/types";
import type { Moment } from "@/lib/live/moments";

/** Decodes a route label from its URL segment ("%2Forders" or "orders" → "/orders"). */
export function routeFromParam(param: string): string {
  let r = param;
  try {
    r = decodeURIComponent(param);
  } catch {
    // keep as is
  }
  return r.startsWith("/") || r === "unmatched" ? r : `/${r}`;
}

export interface StatusBar {
  label: string;
  share: number;
  tone: "ink" | "waiting" | "failed" | "ink3";
}

/** Status-code shares over the minute; 429s split out when the limiter rate is known. */
export function statusBars(snap: RouteSnapshot | undefined, limitedRps?: number): StatusBar[] {
  const total = snap?.count ?? 0;
  if (!snap || total === 0) return [];
  const c = snap.codes;
  const limited = Math.min(c["4xx"] ?? 0, Math.round((limitedRps ?? 0) * snap.window_s));
  const bars: StatusBar[] = [{ label: "2xx", share: (c["2xx"] ?? 0) / total, tone: "ink" }];
  if (limitedRps !== undefined)
    bars.push({ label: "429 limited", share: limited / total, tone: "waiting" });
  bars.push({
    label: limitedRps !== undefined ? "other 4xx" : "4xx",
    share: ((c["4xx"] ?? 0) - limited) / total,
    tone: "ink3",
  });
  bars.push({ label: "5xx", share: (c["5xx"] ?? 0) / total, tone: "failed" });
  const other = (c["1xx"] ?? 0) + (c["3xx"] ?? 0) + (c.other ?? 0);
  if (other > 0) bars.push({ label: "other", share: other / total, tone: "ink3" });
  return bars;
}

/** Endpoints of a route's upstream, from the rules. */
export function endpointsOf(rules: RuleSet | undefined, rule: RouteRule | undefined): string[] {
  if (!rule) return [];
  const up = rules?.upstreams?.[rule.upstream];
  const list = up?.endpoints?.length ? up.endpoints : up?.url ? [up.url] : [rule.upstream];
  return list.map((u) => {
    try {
      const x = new URL(u);
      return x.port ? `${x.hostname}:${x.port}` : x.hostname;
    } catch {
      return u;
    }
  });
}

export interface HedgeSegment {
  from: number;
  to: number;
  hedged: boolean;
  version: number;
}

/**
 * Splits the timeline into spans with and without a hedge rule on the route,
 * from the versions whose rules are known.
 */
export function hedgeSegments(
  moments: Moment[],
  versions: Map<number, RulesVersion>,
  route: string,
): HedgeSegment[] {
  const out: HedgeSegment[] = [];
  for (const m of moments) {
    const v = m.rulesVersion;
    if (v === undefined) continue;
    const rv = versions.get(v);
    if (!rv?.rules) continue;
    const hedged = !!rv.rules.routes.find((r) => r.match.path_prefix === route)?.hedge;
    const last = out[out.length - 1];
    if (last && last.version === v) last.to = m.t + 1000;
    else out.push({ from: m.t, to: m.t + 1000, hedged, version: v });
  }
  return out;
}

/** Median of the per-second p99 within spans that match `hedged`. */
export function p99Within(
  moments: Moment[],
  route: string,
  segs: HedgeSegment[],
  hedged: boolean,
): { p99?: number; seconds: number } {
  const vals: number[] = [];
  for (const m of moments) {
    const r = m.routes[route];
    if (!r || r.count === 0) continue;
    if (segs.some((s) => s.hedged === hedged && m.t >= s.from && m.t < s.to)) vals.push(r.p99_ms);
  }
  if (vals.length === 0) return { seconds: 0 };
  vals.sort((a, b) => a - b);
  return { p99: vals[Math.floor(vals.length / 2)], seconds: vals.length };
}

export function methodsText(rule: RouteRule | undefined): string {
  const m = rule?.match.method;
  if (!m?.length) return "Every method";
  if (m.length === 1) return `${m[0]}`;
  return `${m.slice(0, -1).join(", ")} and ${m[m.length - 1]}`;
}
