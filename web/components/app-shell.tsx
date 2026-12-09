import type { ReactNode } from "react";

const NAV = [
  { label: "Traffic", href: "/", enabled: true },
  { label: "Rules", href: "/rules", enabled: false },
  { label: "Captures", href: "/captures", enabled: false },
  { label: "Load", href: "/load", enabled: false },
] as const;

export function AppShell({ children }: { children: ReactNode }) {
  return (
    <div className="shell">
      <header className="header" role="banner">
        <span className="brand">Chokepoint</span>
        <nav aria-label="Primary">
          <ul>
            {NAV.map((item) => (
              <li key={item.label}>
                {item.enabled ? (
                  <a href={item.href} aria-current={item.href === "/" ? "page" : undefined}>
                    {item.label}
                  </a>
                ) : (
                  <span aria-disabled="true" className="disabled">
                    {item.label}
                  </span>
                )}
              </li>
            ))}
          </ul>
        </nav>
      </header>
      <main>{children}</main>
    </div>
  );
}
