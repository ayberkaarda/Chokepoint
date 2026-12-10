import "server-only";
import type { BreakerState, PolicySnapshot, RoutePolicy } from "@/lib/api/types";

// Stage figures the stats API does not carry yet (limiter refusals, injected
// faults, breaker state, retries and hedges) come from the proxy's own
// metrics in Prometheus. Only these fixed queries are ever sent.

const WINDOW = "15s";
const QUERIES = {
  limited: `sum by (route) (rate(chokepoint_ratelimit_rejected_total[${WINDOW}]))`,
  faults: `sum by (route, type) (rate(chokepoint_faults_injected_total[${WINDOW}]))`,
  breaker: `max by (route) (chokepoint_breaker_state)`,
  retries: `sum by (route) (rate(chokepoint_retries_total[${WINDOW}]))`,
  hedges: `sum by (route, outcome) (rate(chokepoint_hedges_total[${WINDOW}]))`,
  exhausted: `sum by (route, kind) (rate(chokepoint_retry_budget_exhausted_total[${WINDOW}]))`,
} as const;

interface PromVector {
  status: string;
  data?: { result?: { metric: Record<string, string>; value: [number, string] }[] };
}

export function prometheusUrl(): string | undefined {
  const u = process.env.CHOKEPOINT_PROMETHEUS_URL;
  return u ? u.replace(/\/+$/, "") : undefined;
}

const BREAKER: Record<string, BreakerState> = { "0": "closed", "1": "open", "2": "half_open" };

/** Folds Prometheus vectors into per-route policy figures. */
export function foldPolicy(
  results: Partial<Record<keyof typeof QUERIES, PromVector>>,
): Record<string, RoutePolicy> {
  // Keyed by the Prometheus route label, which whoever can write metrics
  // chooses: a Map, so "__proto__" or "constructor" is an ordinary route.
  const routes = new Map<string, RoutePolicy>();
  const at = (r: string) => {
    let p = routes.get(r);
    if (!p) routes.set(r, (p = {}));
    return p;
  };
  const each = (v: PromVector | undefined, fn: (m: Record<string, string>, n: number) => void) => {
    for (const s of v?.data?.result ?? []) {
      const n = Number(s.value[1]);
      if (s.metric.route && Number.isFinite(n)) fn(s.metric, n);
    }
  };
  each(results.limited, (m, n) => (at(m.route!).limited_rps = n));
  each(results.faults, (m, n) => {
    const p = at(m.route!);
    const t = m.type as "delay" | "status" | "drop";
    if (t === "delay" || t === "status" || t === "drop") (p.faults_rps ??= {})[t] = n;
  });
  each(results.breaker, (m, n) => {
    const s = BREAKER[String(n)];
    if (s) at(m.route!).breaker = s;
  });
  each(results.retries, (m, n) => (at(m.route!).retries_rps = n));
  each(results.hedges, (m, n) => {
    const o = m.outcome as "won" | "lost" | "cancelled";
    if (o === "won" || o === "lost" || o === "cancelled") (at(m.route!).hedges_rps ??= {})[o] = n;
  });
  each(results.exhausted, (m, n) => {
    const k = m.kind as "retry" | "hedge";
    if (k === "retry" || k === "hedge") (at(m.route!).budget_exhausted_rps ??= {})[k] = n;
  });
  // Object.fromEntries defines own properties; it never calls the __proto__ setter.
  return Object.fromEntries(routes);
}

let cache: { at: number; value: PolicySnapshot } | undefined;
let inflight: Promise<PolicySnapshot> | undefined;

/** Policy figures, cached for two seconds and shared by every caller. */
export async function getPolicy(now = Date.now()): Promise<PolicySnapshot> {
  if (cache && now - cache.at < 2000) return cache.value;
  inflight ??= fetchPolicy().finally(() => (inflight = undefined));
  const value = await inflight;
  cache = { at: Date.now(), value };
  return value;
}

async function fetchPolicy(): Promise<PolicySnapshot> {
  const base = prometheusUrl();
  if (!base) return { source: "none", routes: {} };
  try {
    const entries = await Promise.all(
      Object.entries(QUERIES).map(async ([key, q]) => {
        const res = await fetch(`${base}/api/v1/query?query=${encodeURIComponent(q)}`, {
          cache: "no-store",
          signal: AbortSignal.timeout(1500),
        });
        if (!res.ok) throw new Error(String(res.status));
        return [key, (await res.json()) as PromVector] as const;
      }),
    );
    // The proxy exports every 5 s and Prometheus scrapes every 5 s.
    return { source: "prometheus", age_s: 10, routes: foldPolicy(Object.fromEntries(entries)) };
  } catch {
    return { source: "none", routes: {} };
  }
}
