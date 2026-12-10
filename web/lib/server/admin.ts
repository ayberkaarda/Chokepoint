import "server-only";
import { exposureProblem } from "./guards";

// Server-side access to the admin API. The bearer token lives only in the
// server's environment and is added here; nothing in this module is ever
// sent to the browser.

export function adminBase(): string {
  return (process.env.CHOKEPOINT_ADMIN_URL ?? "http://127.0.0.1:8081").replace(/\/+$/, "");
}

export function adminWsUrl(): string {
  return adminBase().replace(/^http/, "ws") + "/ws";
}

let warned = false;

/**
 * The token header, unless the dashboard is reachable from the network with
 * no host names configured (see exposureProblem): then nothing, with one
 * error in the log saying why.
 */
export function authHeaders(): Record<string, string> {
  const token = process.env.CHOKEPOINT_ADMIN_TOKEN;
  if (!token) return {};
  const problem = exposureProblem();
  if (problem) {
    if (!warned) {
      warned = true;
      console.error(`chokepoint-web: ${problem}`);
    }
    return {};
  }
  return { Authorization: `Bearer ${token}` };
}

export async function adminFetch(path: string, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers);
  for (const [k, v] of Object.entries(authHeaders())) headers.set(k, v);
  return fetch(adminBase() + path, {
    ...init,
    headers,
    cache: "no-store",
    redirect: "manual",
    signal: init.signal ?? AbortSignal.timeout(35_000),
  });
}

/** GET a JSON document from the admin API; throws on a non-2xx answer. */
export async function adminJson<T>(path: string): Promise<T> {
  const res = await adminFetch(path, { signal: AbortSignal.timeout(5_000) });
  if (!res.ok) throw new Error(`admin ${path}: ${res.status}`);
  return (await res.json()) as T;
}
