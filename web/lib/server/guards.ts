// Request guards of the dashboard server: host names (DNS rebinding),
// cross-site requests (CSRF) and content types.

const DEFAULT_HOSTS = ["localhost", "127.0.0.1", "[::1]", "::1"];

/**
 * Common multi-part public suffixes. A wildcard directly over one of them
 * ("*.co.uk") would match every site registered under it, so it is refused.
 * Not the full Public Suffix List: name your own domain ("*.lab.example.co.uk").
 */
export const MULTI_PART_SUFFIXES = new Set([
  "co.uk",
  "org.uk",
  "ac.uk",
  "gov.uk",
  "me.uk",
  "ltd.uk",
  "plc.uk",
  "net.uk",
  "com.tr",
  "org.tr",
  "net.tr",
  "edu.tr",
  "gov.tr",
  "gen.tr",
  "web.tr",
  "bel.tr",
  "com.au",
  "net.au",
  "org.au",
  "edu.au",
  "gov.au",
  "co.nz",
  "org.nz",
  "net.nz",
  "co.jp",
  "ne.jp",
  "or.jp",
  "ac.jp",
  "go.jp",
  "co.kr",
  "or.kr",
  "com.cn",
  "net.cn",
  "org.cn",
  "com.hk",
  "com.sg",
  "com.tw",
  "co.in",
  "net.in",
  "org.in",
  "co.za",
  "org.za",
  "com.br",
  "net.br",
  "org.br",
  "com.mx",
  "com.ar",
  "co.il",
  "org.il",
  "com.ru",
  "com.ua",
  "co.id",
  "com.my",
  "com.ph",
  "com.vn",
  "com.pl",
  "com.es",
  "com.de",
  "co.at",
  "or.at",
  "co.it",
]);

const warnedFor = new Set<string>();

function warnOnce(pattern: string, why: string) {
  if (warnedFor.has(pattern)) return;
  warnedFor.add(pattern);
  console.warn(`CHOKEPOINT_WEB_HOSTS: "${pattern}" ${why}`);
}

/**
 * Checks one host pattern: returns it normalised (lower case, port removed)
 * or undefined when it is refused.
 *
 * - "*", single-label wildcards ("*.com") and wildcards over a common
 *   multi-part public suffix ("*.co.uk") are refused: they would let a
 *   DNS-rebinding page through, and the same-origin check cannot help then
 *   (under rebinding the page's Origin equals the Host it sends).
 * - A port is removed with a warning: the Host check ignores ports.
 */
export function hostPattern(raw: string): string | undefined {
  let p = raw.trim().toLowerCase();
  if (!p) return undefined;
  const port = /^(\[[^\]]*\]|[^:]+):(\d+)$/.exec(p);
  if (port) {
    warnOnce(raw.trim(), "has a port, which is ignored: host names are matched without ports");
    p = port[1]!;
  }
  if (p === "*") {
    warnOnce(p, "is ignored; name the dashboard's host names instead");
    return undefined;
  }
  if (p.startsWith("*.")) {
    const base = p.slice(2);
    if (!base.includes(".") || MULTI_PART_SUFFIXES.has(base) || base.includes("*")) {
      warnOnce(p, "is ignored: a wildcard must sit under your own domain (e.g. *.lab.example.com)");
      return undefined;
    }
  }
  return p;
}

/** Host name patterns allowed in the Host header (port ignored). */
export function allowedHosts(env: string | undefined = process.env.CHOKEPOINT_WEB_HOSTS): string[] {
  const extra: string[] = [];
  for (const raw of (env ?? "").split(",")) {
    const p = hostPattern(raw);
    if (p) extra.push(p);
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

/** Loopback host names: localhost, 127.0.0.0/8 and ::1 (with or without brackets). */
export function isLoopback(name: string): boolean {
  const n = name.trim().toLowerCase();
  return (
    n === "localhost" || n === "::1" || n === "[::1]" || /^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(n)
  );
}

/**
 * A read must not come from another site either: a cross-site page cannot
 * read the answer, but it could time it or learn its size (for example
 * /captures?q=text:"..." against unredacted bodies). Browsers say where a
 * request comes from in Sec-Fetch-Site: the dashboard's own pages send
 * same-origin, an address typed or bookmarked sends none. A client without
 * the header (curl, a script) is not a browser page and is let through on a
 * loopback Host only.
 */
export function checkReadSite(headers: Headers): GuardResult {
  const site = headers.get("sec-fetch-site");
  if (site !== null) {
    if (site === "same-origin" || site === "none") return { ok: true };
    return { ok: false, status: 403, error: "cross-site request refused" };
  }
  const host = headers.get("host");
  if (host && isLoopback(hostName(host))) return { ok: true };
  return { ok: false, status: 403, error: "Sec-Fetch-Site required" };
}

/**
 * The dashboard adds the admin token to every relayed call, and its own
 * checks (Host, Origin, Sec-Fetch-Site) only stop browsers: any program that
 * reaches the port can send "Host: localhost". So when the server listens
 * beyond loopback (HOSTNAME, which the standalone server binds; it defaults
 * to 0.0.0.0) and nobody named the host names or origins it is served under,
 * the token is not attached. Returns why, or undefined when the token may be
 * used. The image sets CHOKEPOINT_WEB_IN_CONTAINER=1: inside a container the
 * server always listens on 0.0.0.0 and the port mapping decides who can
 * reach it (Compose publishes it on 127.0.0.1 only).
 */
export function exposureProblem(
  env: Record<string, string | undefined> = process.env,
): string | undefined {
  if (env.CHOKEPOINT_WEB_IN_CONTAINER === "1") return undefined;
  const bind = (env.HOSTNAME ?? "").trim() || "0.0.0.0";
  if (isLoopback(bind)) return undefined;
  const named =
    allowedHosts(env.CHOKEPOINT_WEB_HOSTS).length > DEFAULT_HOSTS.length ||
    allowedOrigins(env.CHOKEPOINT_WEB_ORIGINS).length > 0;
  if (named) return undefined;
  return (
    `the dashboard listens on ${bind}, beyond loopback, and neither CHOKEPOINT_WEB_HOSTS ` +
    `nor CHOKEPOINT_WEB_ORIGINS is set: CHOKEPOINT_ADMIN_TOKEN is not added to admin calls. ` +
    `Listen on 127.0.0.1 (HOSTNAME=127.0.0.1, or pnpm start / pnpm dev), or put an ` +
    `authenticating reverse proxy in front and name its host in CHOKEPOINT_WEB_HOSTS.`
  );
}

/** Mutating requests must declare a JSON body (a form cannot). */
export function checkJsonContentType(headers: Headers): GuardResult {
  const ct = (headers.get("content-type") ?? "").split(";")[0]?.trim().toLowerCase();
  if (ct !== "application/json") {
    return { ok: false, status: 415, error: "Content-Type must be application/json" };
  }
  return { ok: true };
}
