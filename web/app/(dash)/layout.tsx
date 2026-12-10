import type { ReactNode } from "react";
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

export default function DashLayout({ children }: { children: ReactNode }) {
  return (
    <>
      <a href="#main" className="skip-link">
        Skip to content
      </a>
      <TopBar proxyName={proxyName()} />
      {children}
    </>
  );
}
