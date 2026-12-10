"use client";

import type { RulesVersion } from "@/lib/api/types";
import { ago, hhmm } from "@/lib/format";
import s from "./rules.module.css";

export interface RailProps {
  versions: RulesVersion[];
  current: number;
  /** The draft's would-be number, when there is an unsaved draft. */
  draft?: number;
  selected?: number;
  onSelect: (version: number | undefined) => void;
  /** How many kept versions to show before the live one. */
  history?: number;
}

const RING = 11;

/**
 * History as a line of rings: kept versions in --band, the live one in --ok,
 * the draft in --accent joined by a dashed accent line. Each stop is a
 * button: an old version opens read-only with a rollback.
 */
export function VersionRail({
  versions,
  current,
  draft,
  selected,
  onSelect,
  history = 3,
}: RailProps) {
  const sorted = [...versions].sort((a, b) => a.version - b.version);
  const liveIdx = sorted.findIndex((v) => v.version === current);
  const shown = sorted.slice(Math.max(0, liveIdx - history), liveIdx + 1);
  const stops: { key: string; version?: number; x: number }[] = [];
  const count = shown.length + 1; // the draft slot is always reserved, so nothing shifts
  shown.forEach((v, i) =>
    stops.push({ key: `v${v.version}`, version: v.version, x: (i + 0.5) / count }),
  );
  const draftX = (count - 0.5) / count;
  const liveX = stops[stops.length - 1]?.x ?? 0.5;

  return (
    <nav className={s.rail} aria-label="Rule versions">
      <svg width="100%" height="56" aria-hidden="true">
        <line x1="0" x2={`${liveX * 100}%`} y1="22" y2="22" stroke="var(--band)" strokeWidth="4" />
        {draft !== undefined && (
          <line
            x1={`${liveX * 100}%`}
            x2="100%"
            y1="22"
            y2="22"
            stroke="var(--accent)"
            strokeWidth="2"
            strokeDasharray="6 5"
          />
        )}
      </svg>
      <div className={s.railStops}>
        {shown.map((v, i) => {
          const live = v.version === current;
          const isSel = selected === v.version;
          const stop = stops[i]!;
          return (
            <button
              key={v.version}
              type="button"
              className={`${s.stop} ${isSel ? s.stopSelected : ""}`}
              style={{ left: `${stop.x * 100}%` }}
              aria-current={live ? "true" : undefined}
              aria-pressed={isSel}
              aria-label={
                live
                  ? `v${v.version}, live since ${hhmm(v.created_at)}`
                  : `v${v.version}, ${hhmm(v.created_at)}, view and roll back`
              }
              onClick={() => onSelect(live || isSel ? undefined : v.version)}
            >
              <svg className={s.ringSlot} viewBox="0 0 28 28" aria-hidden="true">
                <circle
                  cx="14"
                  cy="14"
                  r={RING}
                  fill="var(--bg)"
                  stroke={live ? "var(--ok)" : isSel ? "var(--accent)" : "var(--ink-2)"}
                  strokeWidth={live ? 3 : 2.5}
                />
              </svg>
              <span className={s.stopName}>v{v.version}</span>
              <span className={`${s.stopMeta} ${live ? s.stopLive : ""}`}>
                {hhmm(v.created_at)},{" "}
                {live
                  ? `live ${ago(v.created_at)}`
                  : v.source === "rollback"
                    ? "rollback"
                    : "history"}
              </span>
            </button>
          );
        })}
        {draft !== undefined && (
          <div className={s.stop} style={{ left: `${draftX * 100}%`, cursor: "default" }}>
            <svg className={s.ringSlot} viewBox="0 0 28 28" aria-hidden="true">
              <circle
                cx="14"
                cy="14"
                r={RING}
                fill="var(--bg)"
                stroke="var(--accent)"
                strokeWidth={3}
              />
            </svg>
            <span className={s.stopName}>v{draft}</span>
            <span className={`${s.stopMeta} ${s.stopDraft}`}>draft, unsaved</span>
          </div>
        )}
      </div>
    </nav>
  );
}
