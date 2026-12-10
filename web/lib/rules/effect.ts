// Expected effect of a draft on live traffic: for each route whose policies
// change, what its faults would hold or answer at the current request rate.
// Faults are drawn in order; the first status or drop that fires ends the
// evaluation, so later faults see only what earlier ones let through.

import type { FaultRule, RouteRule, RuleSet } from "@/lib/api/types";

export interface FaultRates {
  /** Requests held by delay faults per second, and the delay of the first one. */
  held: number;
  heldMs?: number;
  /** Requests answered by status faults per second, by code. */
  injected: Record<string, number>;
  dropped: number;
}

export function faultRates(faults: FaultRule[] | undefined, rps: number): FaultRates {
  const out: FaultRates = { held: 0, injected: {}, dropped: 0 };
  let remaining = rps;
  for (const f of faults ?? []) {
    const p = Math.min(Math.max(f.probability ?? 0, 0), 1);
    if (f.type === "delay") {
      out.held += remaining * p;
      out.heldMs ??= f.ms;
    } else if (f.type === "status") {
      const x = remaining * p;
      const code = String(f.code ?? "?");
      out.injected[code] = (out.injected[code] ?? 0) + x;
      remaining -= x;
    } else if (f.type === "drop") {
      const x = remaining * p;
      out.dropped += x;
      remaining -= x;
    }
  }
  return out;
}

export interface EffectRow {
  label: string;
  from: string;
  to: string;
  /** Numeric values when the row is a rate, for the mini flow. */
  fromRps?: number;
  toRps?: number;
}

export interface RouteEffect {
  route: string;
  rps: number;
  live?: FaultRates;
  draft?: FaultRates;
  rows: EffectRow[];
}

/** Stable JSON: object keys sorted, so key order does not count as a change. */
function stable(v: unknown): string {
  if (Array.isArray(v)) return `[${v.map(stable).join(",")}]`;
  if (v && typeof v === "object") {
    const o = v as Record<string, unknown>;
    return `{${Object.keys(o)
      .filter((k) => o[k] !== undefined)
      .sort()
      .map((k) => `${JSON.stringify(k)}:${stable(o[k])}`)
      .join(",")}}`;
  }
  return JSON.stringify(v ?? null);
}

const same = (a: unknown, b: unknown) => stable(a) === stable(b);

function rate(v: number): string {
  if (v === 0) return "0";
  if (v < 10) return v.toFixed(1).replace(/\.0$/, "");
  return String(Math.round(v));
}

function limitText(r: RouteRule["rate_limit"]): string {
  return r ? `${r.limit} per ${r.window}` : "none";
}

function breakerText(b: RouteRule["breaker"]): string {
  return b ? `${Math.round(b.error_rate * 100)}% for ${b.open_for}` : "none";
}

/** Per-route effects of a draft against the live rules, at the given rates (rps by route). */
export function expectedEffects(
  live: RuleSet | undefined,
  draft: RuleSet | undefined,
  rates: Record<string, number>,
): RouteEffect[] {
  if (!draft || !Array.isArray(draft.routes)) return [];
  const liveRoutes = new Map((live?.routes ?? []).map((r) => [r.match?.path_prefix, r]));
  const draftRoutes = new Map(draft.routes.map((r) => [r?.match?.path_prefix, r]));
  const prefixes = [...new Set([...liveRoutes.keys(), ...draftRoutes.keys()])].filter(
    (p): p is string => typeof p === "string",
  );
  const out: RouteEffect[] = [];
  for (const prefix of prefixes) {
    const a = liveRoutes.get(prefix);
    const b = draftRoutes.get(prefix);
    if (same(a, b)) continue;
    const rps = rates[prefix] ?? 0;
    const rows: EffectRow[] = [];
    if (!a || !b) {
      rows.push({
        label: `Route ${prefix}`,
        from: a ? "present" : "absent",
        to: b ? "added" : "removed",
      });
      out.push({ route: prefix, rps, rows });
      continue;
    }
    let live: FaultRates | undefined;
    let next: FaultRates | undefined;
    if (!same(a.faults, b.faults)) {
      live = faultRates(a.faults, rps);
      next = faultRates(b.faults, rps);
      if (live.held > 0 || next.held > 0) {
        const ms = next.heldMs ?? live.heldMs;
        rows.push({
          label: `Held${ms ? ` ${ms} ms` : ""} on ${prefix}`,
          from: rate(live.held),
          to: `${rate(next.held)} rps`,
          fromRps: live.held,
          toRps: next.held,
        });
      }
      for (const code of new Set([...Object.keys(live.injected), ...Object.keys(next.injected)])) {
        const x = live.injected[code] ?? 0;
        const y = next.injected[code] ?? 0;
        rows.push({
          label: `Injected ${code} on ${prefix}`,
          from: rate(x),
          to: `${rate(y)} rps`,
          fromRps: x,
          toRps: y,
        });
      }
      if (live.dropped > 0 || next.dropped > 0) {
        rows.push({
          label: `Dropped on ${prefix}`,
          from: rate(live.dropped),
          to: `${rate(next.dropped)} rps`,
          fromRps: live.dropped,
          toRps: next.dropped,
        });
      }
    }
    if (!same(a.rate_limit, b.rate_limit)) {
      rows.push({
        label: `Rate limit on ${prefix}`,
        from: limitText(a.rate_limit),
        to: limitText(b.rate_limit),
      });
    }
    if (!same(a.breaker, b.breaker)) {
      rows.push({
        label: `Breaker on ${prefix}`,
        from: breakerText(a.breaker),
        to: breakerText(b.breaker),
      });
    }
    if (!same(a.upstream, b.upstream)) {
      rows.push({ label: `Upstream of ${prefix}`, from: a.upstream, to: b.upstream });
    }
    if (!same(a.retry, b.retry) || !same(a.hedge, b.hedge)) {
      rows.push({
        label: `Retries and hedging on ${prefix}`,
        from: a.retry || a.hedge ? "on" : "off",
        to: b.retry || b.hedge ? "on" : "off",
      });
    }
    if (rows.length === 0)
      rows.push({ label: `Other settings on ${prefix}`, from: "live", to: "changed" });
    out.push({ route: prefix, rps, live, draft: next, rows });
  }
  return out.sort((x, y) => y.rps - x.rps);
}
