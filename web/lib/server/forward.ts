import "server-only";
import { adminFetch } from "./admin";
import { headerCap, MAX_QUERY_VALUE, MUTATING, filterQuery, matchEndpoint } from "./allowlist";
import { checkJsonContentType, checkReadSite, checkSameOrigin, hostAllowed } from "./guards";

const MAX_BODY = 1 << 20; // 1 MiB, the largest edit the admin API accepts

// Response headers passed back to the browser. Reports keep their own
// strict CSP and framing headers.
const PASS_RESPONSE = [
  "content-type",
  "etag",
  "retry-after",
  "content-disposition",
  "content-security-policy",
  "x-frame-options",
  "referrer-policy",
  "x-content-type-options",
];

function jsonError(status: number, error: string, details?: string[]): Response {
  return Response.json(details ? { error, details } : { error }, {
    status,
    headers: { "Cache-Control": "no-store" },
  });
}

/**
 * Reads a request body, counting bytes as they stream in, and gives up past
 * `max` bytes (undefined) without buffering the rest.
 */
export async function readCapped(req: Request, max: number): Promise<string | undefined> {
  if (!req.body) return "";
  const reader = req.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    total += value.byteLength;
    if (total > max) {
      await reader.cancel().catch(() => undefined);
      return undefined;
    }
    chunks.push(value);
  }
  const all = new Uint8Array(total);
  let at = 0;
  for (const c of chunks) {
    all.set(c, at);
    at += c.byteLength;
  }
  return new TextDecoder().decode(all);
}

/**
 * Forwards one browser request to the admin API if the allowlist names it:
 * checks host, same-origin and content type, copies only allowed query
 * parameters and headers, adds the token, and copies back only allowed
 * response headers.
 */
export async function forwardAdmin(req: Request, segments: string[]): Promise<Response> {
  if (!hostAllowed(req.headers.get("host"))) return jsonError(403, "host not allowed");

  const path = "/" + segments.map((s) => encodeURIComponent(s)).join("/");
  const endpoint = matchEndpoint(req.method, path);
  if (!endpoint) return jsonError(404, "not an allowed admin endpoint");

  const headers = new Headers();
  let body: string | undefined;
  if (MUTATING.has(req.method)) {
    const same = checkSameOrigin(req.headers);
    if (!same.ok) return jsonError(same.status, same.error);
    const ct = checkJsonContentType(req.headers);
    if (!ct.ok) return jsonError(ct.status, ct.error);
    const len = Number(req.headers.get("content-length") ?? 0);
    if (len > MAX_BODY) return jsonError(413, "body too large");
    const text = await readCapped(req, MAX_BODY);
    if (text === undefined) return jsonError(413, "body too large");
    if (endpoint.body) {
      body = text;
      headers.set("Content-Type", "application/json");
    }
  } else {
    const site = checkReadSite(req.headers);
    if (!site.ok) return jsonError(site.status, site.error);
  }
  for (const name of endpoint.headers ?? []) {
    const v = req.headers.get(name);
    if (v === null) continue;
    if (v.length > headerCap(name)) {
      return jsonError(431, `header ${name} is longer than ${headerCap(name)} bytes`);
    }
    headers.set(name, v);
  }
  headers.set(
    "Accept",
    req.headers.get("accept")?.includes("text/html") ? "text/html" : "application/json",
  );

  const filtered = filterQuery(endpoint, new URL(req.url).searchParams);
  if (filtered.tooLong) {
    return jsonError(
      414,
      `query parameter ${filtered.tooLong} is longer than ${MAX_QUERY_VALUE} characters`,
    );
  }
  const query = filtered.query.toString();
  let res: Response;
  try {
    res = await adminFetch(path + (query ? `?${query}` : ""), {
      method: req.method,
      headers,
      body,
    });
  } catch {
    return jsonError(502, "admin API unreachable");
  }
  const out = new Headers({ "Cache-Control": "no-store" });
  for (const name of PASS_RESPONSE) {
    const v = res.headers.get(name);
    if (v !== null) out.set(name, v);
  }
  return new Response(res.body, { status: res.status, headers: out });
}
