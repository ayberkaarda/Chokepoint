"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";
import { useEffect, useState } from "react";
import { useLive } from "@/components/live/use-live";
import { LogoMark } from "@/components/ui/icons";
import { clock } from "@/lib/format";
import s from "./shell.module.css";

export const TABS = [
  { label: "Flow", href: "/" },
  { label: "Routes", href: "/routes" },
  { label: "Rules", href: "/rules" },
  { label: "Captures", href: "/captures" },
  { label: "Load runs", href: "/load" },
] as const;

export function isActive(pathname: string, href: string): boolean {
  return href === "/" ? pathname === "/" : pathname === href || pathname.startsWith(href + "/");
}

const STATUS_TEXT = {
  live: "live, 1 s snapshots",
  connecting: "connecting",
  down: "admin API unreachable",
  closed: "stream closed",
} as const;

export function TopBar({ proxyName }: { proxyName: string }) {
  const pathname = usePathname() ?? "/";
  const live = useLive();
  const [now, setNow] = useState<number | null>(null);
  useEffect(() => {
    const first = setTimeout(() => setNow(Date.now()), 0);
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => {
      clearTimeout(first);
      clearInterval(id);
    };
  }, []);
  const version = live.latest?.rules_version;
  const tone = live.status === "live" ? s.dotLive : live.status === "down" ? s.dotDown : s.dotWait;

  return (
    <header className={s.top}>
      <Link href="/" className={s.brand} aria-label="Chokepoint, traffic flow">
        <LogoMark className="c-accent" />
        <span>Chokepoint</span>
      </Link>
      <nav aria-label="Main" className={s.tabs}>
        <ul>
          {TABS.map((t) => {
            const active = isActive(pathname, t.href);
            return (
              <li key={t.href}>
                <Link href={t.href} className={s.tab} aria-current={active ? "page" : undefined}>
                  {t.label}
                </Link>
              </li>
            );
          })}
        </ul>
      </nav>
      <div className={s.meta}>
        <span className="mono c-ink2">{proxyName}</span>
        <span className="c-ink2">
          rules <b className="c-ink tnum">{version !== undefined ? `v${version}` : "–"}</b>
        </span>
        <span className={s.status} role="status" aria-live="polite">
          <span className={`${s.dot} ${tone}`} aria-hidden="true" />
          {STATUS_TEXT[live.status]}
        </span>
        <time className={`mono tnum ${s.clock}`} suppressHydrationWarning>
          {now === null ? "--:--:--" : clock(now)}
        </time>
      </div>
    </header>
  );
}
