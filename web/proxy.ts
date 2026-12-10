import { NextResponse, type NextRequest } from "next/server";
import { hostAllowed } from "@/lib/server/guards";

// Security headers for every page, with a fresh CSP nonce per request.
//
// Scripts: only Next's own scripts carrying the nonce ('strict-dynamic' lets
// them load their chunks and the editor's workers). Styles: 'unsafe-inline'
// is kept because React style attributes (chart geometry) and the Monaco
// editor's injected style sheets cannot carry a nonce; style injection
// cannot run script, so the trade-off is limited to CSS.

export function buildCsp(nonce: string, dev: boolean): string {
  return [
    "default-src 'self'",
    `script-src 'self' 'nonce-${nonce}' 'strict-dynamic'${dev ? " 'unsafe-eval'" : ""}`,
    "style-src 'self' 'unsafe-inline'",
    "img-src 'self' data: blob:",
    "font-src 'self' data:",
    "connect-src 'self'",
    "worker-src 'self' blob:",
    "frame-src 'none'",
    "object-src 'none'",
    "base-uri 'none'",
    "form-action 'self'",
    "frame-ancestors 'none'",
  ].join("; ");
}

export function proxy(request: NextRequest) {
  if (!hostAllowed(request.headers.get("host"))) {
    return new NextResponse("host not allowed", { status: 403 });
  }
  const nonce = Buffer.from(crypto.randomUUID()).toString("base64");
  const csp = buildCsp(nonce, process.env.NODE_ENV === "development");
  const requestHeaders = new Headers(request.headers);
  requestHeaders.set("x-nonce", nonce);
  requestHeaders.set("Content-Security-Policy", csp);
  const response = NextResponse.next({ request: { headers: requestHeaders } });
  response.headers.set("Content-Security-Policy", csp);
  return response;
}

// Every page request, prefetches included (they render the same HTML, so
// they get the same host check and CSP). Skipped: the API routes (each checks
// the host itself) and Next's own assets.
export const config = {
  matcher: ["/((?!api/|api$|_next/|favicon\\.ico$|icon\\.svg$).*)"],
};
