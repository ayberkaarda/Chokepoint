// Request guards of the dashboard server: host names (DNS rebinding),
// cross-site requests (CSRF) and content types.

const DEFAULT_HOSTS = ["localhost", "127.0.0.1", "[::1]", "::1"];

/** Host name patterns allowed in the Host header (port ignored). */
export function allowedHosts(env: string | undefined = process.env.CHOKEPOINT_WEB_HOSTS): string[] {
  const extra = (env ?? "")
    .split(",")
    .map((s) => s.trim().toLowerCase())
    .filter(Boolean);
  return [...DEFAULT_HOSTS, ...extra];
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
    if (p === "*") return true;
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
export function checkSameOrigin(headers: Headers): GuardResult {
  const site = headers.get("sec-fetch-site");
  const origin = headers.get("origin");
  const host = headers.get("host");
  if (site !== null) {
    if (site !== "same-origin")
      return { ok: false, status: 403, error: "cross-site request refused" };
  }
  if (origin !== null) {
    let originHost: string;
    try {
      originHost = new URL(origin).host.toLowerCase();
    } catch {
      return { ok: false, status: 403, error: "malformed Origin" };
    }
    if (!host || originHost !== host.toLowerCase()) {
      return { ok: false, status: 403, error: "foreign Origin refused" };
    }
    return { ok: true };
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
