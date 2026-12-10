// Browser-side calls to the dashboard's admin relay (/api/admin/...). The
// relay adds the token server-side; the browser never sees it.

import type { ApiError } from "./types";

export class AdminError extends Error {
  constructor(
    readonly status: number,
    readonly body: ApiError,
    readonly etag?: string | null,
  ) {
    super(body.error || `HTTP ${status}`);
  }
  get details(): string[] {
    return this.body.details ?? [];
  }
}

export function adminPath(
  path: string,
  query?: Record<string, string | number | undefined>,
): string {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(query ?? {}))
    if (v !== undefined && v !== "") q.set(k, String(v));
  const s = q.toString();
  return `/api/admin${path}${s ? `?${s}` : ""}`;
}

export interface Answer<T> {
  data: T;
  status: number;
  etag: string | null;
  headers: Headers;
}

async function parse<T>(res: Response): Promise<Answer<T>> {
  const etag = res.headers.get("etag");
  const text = await res.text();
  let body: unknown = undefined;
  if (text) {
    try {
      body = JSON.parse(text);
    } catch {
      body = { error: text.slice(0, 200) };
    }
  }
  if (!res.ok) {
    const err = (body as ApiError | undefined) ?? { error: `HTTP ${res.status}` };
    throw new AdminError(
      res.status,
      { error: err.error ?? `HTTP ${res.status}`, details: err.details },
      etag,
    );
  }
  return { data: body as T, status: res.status, etag, headers: res.headers };
}

export async function getJson<T>(
  path: string,
  query?: Record<string, string | number | undefined>,
  init?: RequestInit,
): Promise<Answer<T>> {
  const res = await fetch(adminPath(path, query), { cache: "no-store", ...init });
  return parse<T>(res);
}

/** A state-changing call: always a JSON body, as the relay requires. */
export async function send<T>(
  method: "PUT" | "POST" | "DELETE",
  path: string,
  body: unknown = {},
  headers: Record<string, string> = {},
): Promise<Answer<T>> {
  const res = await fetch(adminPath(path), {
    method,
    headers: { "Content-Type": "application/json", ...headers },
    body: JSON.stringify(body),
    cache: "no-store",
  });
  return parse<T>(res);
}

/** The path segment of a route label: `/orders` becomes `%2Forders`. */
export function routeSegment(route: string): string {
  return encodeURIComponent(route);
}
