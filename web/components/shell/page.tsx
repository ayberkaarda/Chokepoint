import type { ReactNode } from "react";
import s from "./shell.module.css";

/** Main column plus the inspector on the right (or below, under ~1060 px). */
export function Page({
  children,
  inspector,
  inspectorLabel = "Inspector",
}: {
  children: ReactNode;
  inspector?: ReactNode;
  inspectorLabel?: string;
}) {
  return (
    <div className={s.body}>
      <main id="main" className={s.main} tabIndex={-1}>
        {children}
      </main>
      {inspector !== undefined && (
        <aside className={s.inspector} aria-label={inspectorLabel}>
          {inspector}
        </aside>
      )}
    </div>
  );
}
