import type { ReactNode } from "react";
import { ProxyUrlProvider } from "@/components/live/proxy-url";
import { TopBar } from "@/components/shell/top-bar";

// Every page reads live data per request (and carries a CSP nonce).
export const dynamic = "force-dynamic";

function proxyName(): string {
  try {
    const u = new URL(process.env.CHOKEPOINT_ADMIN_URL ?? "http://127.0.0.1:8081");
    return `${u.hostname} :${u.port || "80"}`;
  } catch {
    return "proxy";
  }
}

/** The data plane's address for copied commands; only an http(s) URL is used. */
function proxyUrl(): string {
  const raw = process.env.CHOKEPOINT_PROXY_URL ?? "http://localhost:8080";
  try {
    const u = new URL(raw);
    if (u.protocol === "http:" || u.protocol === "https:") return u.origin;
  } catch {
    // fall through
  }
  return "http://localhost:8080";
}

export default function DashLayout({ children }: { children: ReactNode }) {
  return (
    <>
      <a href="#main" className="skip-link">
        Skip to content
      </a>
      <TopBar proxyName={proxyName()} />
      <ProxyUrlProvider value={proxyUrl()}>{children}</ProxyUrlProvider>
    </>
  );
}
