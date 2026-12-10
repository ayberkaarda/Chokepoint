// Request guards of the dashboard server: host names (DNS rebinding),
// cross-site requests (CSRF) and content types.

const DEFAULT_HOSTS = ["localhost", "127.0.0.1", "[::1]", "::1"];

let warned = false;

/**
 * Host name patterns allowed in the Host header (port ignored). "*" and
 * wildcards over a single label ("*.com") are refused: they would let a
 * DNS-rebinding page through, and the same-origin check cannot help then
 * (under rebinding the page's Origin equals the Host it sends).
 */
export function allowedHosts(env: string | undefined = process.env.CHOKEPOINT_WEB_HOSTS): string[] {
  const extra: string[] = [];
  for (const raw of (env ?? "").split(",")) {
    const p = raw.trim().toLowerCase();
    if (!p) continue;
    if (p === "*" || (p.startsWith("*.") && !p.slice(2).includes("."))) {
      if (!warned) {
        warned = true;
        console.warn(
          `CHOKEPOINT_WEB_HOSTS: ignoring "${p}"; name the dashboard's host names instead`,
        );
      }
      continue;
    }
    extra.push(p);
  }
  return [...DEFAULT_HOSTS, ...extra];
}

/**
 * Public origins the dashboard is served under when a reverse proxy rewrites
 * the Host header (CHOKEPOINT_WEB_ORIGINS, e.g. "https://dash.example.com").
 */
export function allowedOrigins(
  env: string | undefined = process.env.CHOKEPOINT_WEB_ORIGINS,
): string[] {
  const out: string[] = [];
  for (const raw of (env ?? "").split(",")) {
    const v = raw.trim();
    if (!v) continue;
    try {
      const u = new URL(v);
      if ((u.protocol === "http:" || u.protocol === "https:") && u.host)
        out.push(u.origin.toLowerCase());
    } catch {
      // ignore malformed entries
    }
  }
  return out;
}

/** Strips the port from a Host header value, keeping IPv6 brackets. */
export function hostName(host: string): string {
  const h = host.trim().toLowerCase();
  if (h.startsWith("[")) {
    const end = h.indexOf("]");
    return end > 0 ? h.slice(0, end + 1) : h;
  }
  const colon = h.lastIndexOf(":");
  return colon >= 0 && h.indexOf(":") === colon ? h.slice(0, colon) : h;
}

export function hostAllowed(host: string | null, patterns: string[] = allowedHosts()): boolean {
  if (!host) return false;
  const name = hostName(host);
  return patterns.some((p) => {
    if (p.startsWith("*.")) return name.endsWith(p.slice(1)) && name.length > p.length - 1;
    return name === p;
  });
}

export type GuardResult = { ok: true } | { ok: false; status: number; error: string };

/**
 * A state-changing request must come from this dashboard's own pages: the
 * browser says so in Sec-Fetch-Site, or (older browsers) in an Origin that
 * names the same host. Requests with neither are refused, so a plain form
 * post from another site or a scripted client without them cannot pass.
 */
export function checkSameOrigin(
  headers: Headers,
  origins: string[] = allowedOrigins(),
  hosts: string[] = allowedHosts(),
): GuardResult {
  const site = headers.get("sec-fetch-site");
  const origin = headers.get("origin");
  const host = headers.get("host");
  if (site !== null) {
    if (site !== "same-origin")
      return { ok: false, status: 403, error: "cross-site request refused" };
  }
  if (origin !== null) {
    let u: URL;
    try {
      u = new URL(origin);
    } catch {
      return { ok: false, status: 403, error: "malformed Origin" };
    }
    // A configured public origin (behind a Host-rewriting reverse proxy).
    if (origins.includes(u.origin.toLowerCase())) return { ok: true };
    // Otherwise the page's own origin: same host and port as the request,
    // and an allowed host name.
    if (host && u.host.toLowerCase() === host.toLowerCase() && hostAllowed(u.host, hosts)) {
      return { ok: true };
    }
    return { ok: false, status: 403, error: "foreign Origin refused" };
  }
  if (site === "same-origin") return { ok: true };
  return { ok: false, status: 403, error: "Origin or Sec-Fetch-Site required" };
}

/** Mutating requests must declare a JSON body (a form cannot). */
export function checkJsonContentType(headers: Headers): GuardResult {
  const ct = (headers.get("content-type") ?? "").split(";")[0]?.trim().toLowerCase();
  if (ct !== "application/json") {
    return { ok: false, status: 415, error: "Content-Type must be application/json" };
  }
  return { ok: true };
}
