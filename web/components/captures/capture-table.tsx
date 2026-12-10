"use client";

import { useEffect, useRef, type KeyboardEvent } from "react";
import { Chip } from "@/components/ui/ui";
import type { CaptureSummary } from "@/lib/api/types";
import { captureTag } from "@/lib/captures/stream";
import { bytes, clockMs, msText, statusTone } from "@/lib/format";
import s from "./captures.module.css";

const TONE_COLOR = {
  ok: "var(--ok)",
  waiting: "var(--waiting)",
  failed: "var(--failed)",
  ink: "var(--ink)",
} as const;

/** Latency on a log scale from 0.1 ms to 10 s, as a bar fraction. */
export function latencyFraction(ms: number): number {
  if (!(ms > 0)) return 0;
  const f = (Math.log10(ms) + 1) / 5;
  return Math.min(1, Math.max(0.03, f));
}

export function CaptureTable({
  rows,
  selected,
  fresh,
  pickMode,
  onSelect,
  upstreamOf,
}: {
  rows: CaptureSummary[];
  selected?: string;
  fresh: Set<string>;
  pickMode: boolean;
  onSelect: (id: string) => void;
  /** The upstream a route forwards to, from the rules in force (summaries do not name it). */
  upstreamOf: (route: string) => string | undefined;
}) {
  const bodyRef = useRef<HTMLTableSectionElement>(null);
  const focusId = useRef<string | undefined>(undefined);

  useEffect(() => {
    if (!focusId.current) return;
    const el = bodyRef.current?.querySelector<HTMLElement>(`[data-id="${focusId.current}"]`);
    el?.focus();
    focusId.current = undefined;
  }, [selected]);

  const onKey = (e: KeyboardEvent<HTMLTableRowElement>, i: number) => {
    let next: number | undefined;
    if (e.key === "ArrowDown") next = Math.min(rows.length - 1, i + 1);
    if (e.key === "ArrowUp") next = Math.max(0, i - 1);
    if (e.key === "Home") next = 0;
    if (e.key === "End") next = rows.length - 1;
    if (next !== undefined) {
      e.preventDefault();
      const id = rows[next]?.id;
      if (id) {
        focusId.current = id;
        onSelect(id);
      }
    }
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      onSelect(rows[i]!.id);
    }
  };

  // Roving focus: the selected row (or the first) is the one tab stop.
  const tabStop = rows.some((r) => r.id === selected) ? selected : rows[0]?.id;

  return (
    <div className={s.tableWrap}>
      <table
        className={`${s.table} ${pickMode ? s.pickMode : ""}`}
        aria-label="Captured exchanges, newest first"
        aria-rowcount={rows.length + 1}
      >
        <colgroup>
          <col style={{ width: 118 }} />
          <col style={{ width: 70 }} />
          <col />
          <col style={{ width: 62 }} />
          <col style={{ width: 160 }} />
          <col style={{ width: 96 }} />
          <col style={{ width: 82 }} />
          <col style={{ width: 150 }} />
        </colgroup>
        <thead>
          <tr>
            <th scope="col">Time</th>
            <th scope="col">Method</th>
            <th scope="col">Path</th>
            <th scope="col">Status</th>
            <th scope="col" className={s.num}>
              Latency
            </th>
            <th scope="col">Upstream</th>
            <th scope="col" className={s.num}>
              Size
            </th>
            <th scope="col">Tag</th>
          </tr>
        </thead>
        <tbody ref={bodyRef}>
          {rows.map((r, i) => {
            const tag = captureTag(r);
            const isSel = r.id === selected;
            return (
              <tr
                key={r.id}
                data-id={r.id}
                className={fresh.has(r.id) ? s.newRow : undefined}
                aria-selected={isSel}
                tabIndex={r.id === tabStop ? 0 : -1}
                onClick={() => onSelect(r.id)}
                onKeyDown={(e) => onKey(e, i)}
              >
                <td className="mono tnum">{clockMs(r.time)}</td>
                <td>{r.method}</td>
                <td className="mono" title={r.path + (r.query ? `?${r.query}` : "")}>
                  {r.path}
                  {r.query && <span className={s.muted}>?{r.query}</span>}
                </td>
                <td className="tnum" style={{ color: TONE_COLOR[statusTone(r.status)] }}>
                  {r.status}
                </td>
                <td>
                  <span className={s.latCell}>
                    <span className={s.latBar} aria-hidden="true">
                      <span
                        className={s.latFill}
                        style={{ width: `${latencyFraction(r.duration_ms) * 100}%` }}
                      />
                    </span>
                    <span className="tnum">{msText(r.duration_ms)}</span>
                  </span>
                </td>
                <td className="mono">
                  {r.upstream ?? upstreamOf(r.route) ?? <span className={s.muted}>–</span>}
                </td>
                <td className={s.num}>{bytes(r.resp_size)}</td>
                <td>
                  {tag ? (
                    <Chip tone={tag.tone} bolt={tag.bolt} title={r.error}>
                      {tag.label}
                    </Chip>
                  ) : (
                    <span className={s.muted}>–</span>
                  )}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
