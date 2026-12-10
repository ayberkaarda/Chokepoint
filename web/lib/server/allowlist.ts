// The admin endpoints the dashboard may reach, by method. Anything else is
// refused before a request leaves the dashboard server, so the browser can
// never use the server's token for an endpoint the UI does not need.

export type Method = "GET" | "PUT" | "POST" | "DELETE";

export interface Endpoint {
  method: Method;
  /** Path pattern; `{x}` is one non-empty path segment. */
  pattern: string;
  /** Query parameters passed on; others are dropped. */
  query?: readonly string[];
  /** Whether a request body is forwarded (JSON only). */
  body?: boolean;
  /** Request headers passed on besides Content-Type. */
  headers?: readonly string[];
}

const ID = "[0-9a-f]{16}";
const SEGMENT: Record<string, string> = {
  id: ID,
  a: ID,
  b: ID,
  n: "[0-9]{1,9}",
  run: "[0-9a-f]{16}",
  // A route label: a path prefix, path-escaped into one segment.
  route: "[A-Za-z0-9%._~\\-]{1,512}",
};

export const ENDPOINTS: readonly Endpoint[] = [
  { method: "GET", pattern: "/rules", query: ["format"], headers: ["if-none-match"] },
  {
    method: "PUT",
    pattern: "/rules",
    body: true,
    headers: ["if-match", "x-chokepoint-note"],
  },
  { method: "POST", pattern: "/rules/validate", body: true },
  // Served by newer engines; the editor falls back to its bundled schema.
  { method: "GET", pattern: "/rules/schema" },
  { method: "GET", pattern: "/rules/versions" },
  { method: "GET", pattern: "/rules/versions/{n}", query: ["format"] },
  { method: "POST", pattern: "/rules/rollback/{n}", headers: ["if-match"] },
  { method: "GET", pattern: "/stats", query: ["window"] },
  { method: "GET", pattern: "/stats/routes/{route}", query: ["window"] },
  { method: "GET", pattern: "/stats/routes/{route}/series", query: ["seconds"] },
  { method: "GET", pattern: "/captures", query: ["q", "limit", "before"] },
  { method: "GET", pattern: "/captures/{id}" },
  { method: "POST", pattern: "/captures/{id}/replay", body: true },
  { method: "GET", pattern: "/captures/{a}/diff/{b}" },
  { method: "DELETE", pattern: "/captures" },
  { method: "GET", pattern: "/loadgen/runs" },
  { method: "POST", pattern: "/loadgen/runs", body: true },
  { method: "GET", pattern: "/loadgen/runs/{run}" },
  { method: "POST", pattern: "/loadgen/runs/{run}/stop" },
  { method: "GET", pattern: "/loadgen/runs/{run}/report.html", query: ["download"] },
  { method: "GET", pattern: "/loadgen/compare", query: ["a", "b"] },
  { method: "GET", pattern: "/loadgen/compare.html", query: ["a", "b", "download"] },
];

const compiled = ENDPOINTS.map((e) => ({
  endpoint: e,
  re: new RegExp(
    "^" +
      e.pattern
        .split("/")
        .map((part) => {
          const m = /^\{(\w+)\}$/.exec(part);
          if (!m) return part.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
          const seg = SEGMENT[m[1] ?? ""];
          if (!seg) throw new Error(`no segment rule for ${part}`);
          return seg;
        })
        .join("/") +
      "$",
  ),
}));

/**
 * Finds the endpoint for a method and a path (already joined with leading
 * slash, still percent-encoded). Returns undefined when not allowed.
 */
export function matchEndpoint(method: string, path: string): Endpoint | undefined {
  // Dot segments and doubled slashes never appear in allowed paths; refuse
  // them outright rather than trusting later normalisation.
  if (path.includes("//") || /(^|\/)\.\.?(\/|$)/.test(path)) return undefined;
  if (/%2e/i.test(path) && /(^|\/)(%2e|\.){1,2}(\/|$)/i.test(path)) return undefined;
  for (const { endpoint, re } of compiled) {
    if (endpoint.method === method && re.test(path)) return endpoint;
  }
  return undefined;
}

/** The longest query parameter value passed on (a capture filter is at most 1 KiB). */
export const MAX_QUERY_VALUE = 2048;
/** The longest request header value passed on. */
export const MAX_HEADER_VALUE = 256;
/**
 * The version note's limit: 200 bytes of UTF-8 text, sent RFC 8187-encoded
 * (UTF-8'' plus up to 3 characters per byte = 607), with some slack.
 */
export const MAX_NOTE_HEADER = 640;

export function headerCap(name: string): number {
  return name.toLowerCase() === "x-chokepoint-note" ? MAX_NOTE_HEADER : MAX_HEADER_VALUE;
}

/**
 * Keeps only the endpoint's query parameters. A value over the limit is an
 * error (`tooLong` names it), never silently dropped: a dropped filter would
 * show unfiltered data as if it matched.
 */
export function filterQuery(
  endpoint: Endpoint,
  search: URLSearchParams,
): { query: URLSearchParams; tooLong?: string } {
  const query = new URLSearchParams();
  for (const key of endpoint.query ?? []) {
    const v = search.get(key);
    if (v === null) continue;
    if (v.length > MAX_QUERY_VALUE) return { query, tooLong: key };
    query.set(key, v);
  }
  return { query };
}

export const MUTATING = new Set<string>(["PUT", "POST", "DELETE", "PATCH"]);
