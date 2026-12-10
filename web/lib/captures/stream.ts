// Shaping of capture listings: merging polled pages into one newest-first
// list, tags for the table, and the per-stage counts of the facet strip.

import type { CaptureSummary } from "@/lib/api/types";

export const SLOW_MS = 250;

/** Merges pages newest first by id (ids are hex and sort in capture order), deduplicated, bounded. */
export function mergeCaptures(
  existing: CaptureSummary[],
  incoming: CaptureSummary[],
  cap = 1000,
): CaptureSummary[] {
  const byId = new Map<string, CaptureSummary>();
  for (const c of existing) byId.set(c.id, c);
  for (const c of incoming) byId.set(c.id, c);
  const out = [...byId.values()].sort((a, b) => (a.id < b.id ? 1 : a.id > b.id ? -1 : 0));
  return out.length > cap ? out.slice(0, cap) : out;
}

/** Ids in `next` that were not in `prev` (for the fade-in of new rows). */
export function newIds(prev: CaptureSummary[], next: CaptureSummary[]): Set<string> {
  const seen = new Set(prev.map((c) => c.id));
  return new Set(next.filter((c) => !seen.has(c.id)).map((c) => c.id));
}

export type TagTone = "accent" | "failed" | "waiting" | "neutral";

export interface Tag {
  label: string;
  tone: TagTone;
  bolt?: boolean;
}

/** The tag chip of a row: what happened besides the status, most telling first. */
export function captureTag(c: CaptureSummary): Tag | undefined {
  if (c.fault) return { label: c.fault, tone: "accent", bolt: true };
  if (c.status === 444) return { label: "dropped", tone: "accent", bolt: true };
  if (c.error)
    return { label: c.error.length > 28 ? `${c.error.slice(0, 27)}…` : c.error, tone: "failed" };
  if (c.status === 429) return { label: "rate limited", tone: "waiting" };
  if (c.status === 499) return { label: "client left", tone: "neutral" };
  if (c.replay_of) return { label: "replay", tone: "neutral" };
  if (c.attempts !== undefined && c.attempts > 1)
    return { label: `${c.attempts} attempts`, tone: "neutral" };
  return undefined;
}

export interface Facets {
  matched: number;
  dropped: number;
  slow: number;
  failed: number;
  clientLeft: number;
  retried: number;
}

/** Counts per stage among the listed captures. */
export function facets(list: CaptureSummary[]): Facets {
  const f: Facets = {
    matched: list.length,
    dropped: 0,
    slow: 0,
    failed: 0,
    clientLeft: 0,
    retried: 0,
  };
  for (const c of list) {
    if (c.status === 444) f.dropped++;
    if (c.status === 499) f.clientLeft++;
    if (c.status >= 500) f.failed++;
    if (c.duration_ms > SLOW_MS) f.slow++;
    if ((c.attempts ?? 1) > 1) f.retried++;
  }
  return f;
}

/** Status line text: "201 Created" for the common codes. */
const REASONS: Record<number, string> = {
  101: "Switching Protocols",
  200: "OK",
  201: "Created",
  202: "Accepted",
  204: "No Content",
  301: "Moved Permanently",
  302: "Found",
  304: "Not Modified",
  400: "Bad Request",
  401: "Unauthorized",
  403: "Forbidden",
  404: "Not Found",
  408: "Request Timeout",
  409: "Conflict",
  413: "Payload Too Large",
  422: "Unprocessable Content",
  429: "Too Many Requests",
  444: "Dropped",
  499: "Client Left",
  500: "Internal Server Error",
  502: "Bad Gateway",
  503: "Service Unavailable",
  504: "Gateway Timeout",
};

export function statusText(code: number): string {
  return REASONS[code] ? `${code} ${REASONS[code]}` : String(code);
}

/** The first value of a header, case-insensitively. */
export function header(h: Record<string, string[]> | undefined, name: string): string | undefined {
  if (!h) return undefined;
  const k = Object.keys(h).find((x) => x.toLowerCase() === name.toLowerCase());
  return k ? h[k]?.[0] : undefined;
}
