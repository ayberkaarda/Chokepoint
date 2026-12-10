"use client";

import { useCallback, useRef, type KeyboardEvent, type PointerEvent, type ReactNode } from "react";
import {
  linePath,
  linear,
  linearTicks,
  log,
  logTicks,
  msTick,
  niceMax,
  type Scale,
} from "@/lib/charts/scale";
import s from "./charts.module.css";
import { useWidth } from "./use-width";

export type SeriesRole = "focus" | "ink" | "ink2" | "ink3" | "offered" | "ok" | "failed";

export interface Series {
  id: string;
  /** Label at the line end (no legends). */
  label?: string;
  role: SeriesRole;
  points: { x: number; y: number | undefined }[];
}

export interface Panel {
  height: number;
  /** Title over the panel, left-aligned at the plot start. */
  title?: string;
  y:
    | { kind: "linear"; max?: number; format?: (v: number) => string }
    | { kind: "log"; domain: [number, number] };
  series: Series[];
  thresholds?: { y: number; label: string }[];
  /** A dot on the chart (e.g. where p99 crosses the SLO). */
  marker?: { x: number; y: number; tone: "failed" | "accent" };
}

export interface ChartEvent {
  x: number;
  label: string;
  tone: "ink" | "failed";
}

export interface TimeChartProps {
  panels: Panel[];
  x: { domain: [number, number]; ticks: number[]; format: (v: number) => string };
  events?: ChartEvent[];
  regions?: { from: number; to: number; tone: "failed" | "failedSoft" }[];
  /** A scrubber handle: draggable with the pointer, or with the arrow keys. */
  handle?: {
    x: number;
    onChange: (x: number) => void;
    label: string;
    step: number;
    valueText: string;
  };
  ariaLabel: string;
  /** A data table offered as the chart's text alternative. */
  table?: ReactNode;
  marginLeft?: number;
  marginRight?: number;
  gap?: number;
}

const ROLE: Record<SeriesRole, { stroke: string; width: number; dash?: string }> = {
  focus: { stroke: "var(--accent)", width: 2 },
  ink: { stroke: "var(--ink)", width: 1.8 },
  ink2: { stroke: "var(--ink-2)", width: 1.4 },
  ink3: { stroke: "var(--ink-3)", width: 1.3 },
  offered: { stroke: "var(--ink-3)", width: 1.3, dash: "4 4" },
  ok: { stroke: "var(--ok)", width: 1.6 },
  failed: { stroke: "var(--failed)", width: 1.6 },
};

const LABEL_COLOR: Record<SeriesRole, string> = {
  focus: "var(--accent)",
  ink: "var(--ink)",
  ink2: "var(--ink-2)",
  ink3: "var(--ink-3)",
  offered: "var(--ink-2)",
  ok: "var(--ok)",
  failed: "var(--failed)",
};

function lastPoint(points: Series["points"]) {
  for (let i = points.length - 1; i >= 0; i--) {
    const p = points[i]!;
    if (p.y !== undefined && Number.isFinite(p.y)) return p;
  }
  return undefined;
}

/** Spreads end labels apart so they do not overlap (12 px minimum). */
function spreadLabels(ys: number[], min = 14): number[] {
  const order = ys.map((y, i) => ({ y, i })).sort((a, b) => a.y - b.y);
  for (let k = 1; k < order.length; k++) {
    if (order[k]!.y - order[k - 1]!.y < min) order[k]!.y = order[k - 1]!.y + min;
  }
  const out = new Array<number>(ys.length);
  for (const o of order) out[o.i] = o.y;
  return out;
}

/**
 * Hides event labels that would overlap one already placed; the lines stay.
 * Failed events (breaker open) go first, then the newest changes.
 */
function placeLabels(events: ChartEvent[], xs: (v: number) => number) {
  const sorted = [...events].sort((a, b) => a.x - b.x);
  const order = [
    ...sorted.filter((e) => e.tone === "failed"),
    ...sorted.filter((e) => e.tone !== "failed").reverse(),
  ];
  const spans: [number, number][] = [];
  const shown = new Set<ChartEvent>();
  for (const e of order) {
    const x = xs(e.x);
    const w = e.label.length * 6.6 + 8;
    const span: [number, number] = e.tone === "failed" ? [x - w, x] : [x, x + w];
    if (spans.some(([a, b]) => span[0] < b && span[1] > a)) continue;
    spans.push(span);
    shown.add(e);
  }
  return sorted.map((ev) => ({ ev, show: shown.has(ev) }));
}

export function TimeChart({
  panels,
  x,
  events = [],
  regions = [],
  handle,
  ariaLabel,
  table,
  marginLeft = 56,
  marginRight = 96,
  gap = 34,
}: TimeChartProps) {
  const [ref, width] = useWidth<HTMLDivElement>();
  const svgRef = useRef<SVGSVGElement>(null);
  const top = events.length ? 26 : 12;
  const bottom = 26;
  const titles = panels.some((p) => p.title) ? 18 : 0;
  const height =
    top + panels.reduce((a, p) => a + p.height + titles, 0) + gap * (panels.length - 1) + bottom;
  const plotW = Math.max(10, width - marginLeft - marginRight);
  const xs = linear(x.domain, [marginLeft, marginLeft + plotW]);

  const layout = panels.map((p, i) => {
    const y0 = top + titles + panels.slice(0, i).reduce((a, q) => a + q.height + titles + gap, 0);
    const y1 = y0 + p.height;
    let ys: Scale;
    let ticks: number[];
    let fmt: (v: number) => string;
    if (p.y.kind === "log") {
      ys = log(p.y.domain, [y1, y0]);
      const all = logTicks(p.y.domain);
      // Keep log ticks at least ~28 px apart.
      const every = Math.max(1, Math.ceil((all.length * 28) / Math.max(1, p.height)));
      ticks = all.filter((_, k) => (all.length - 1 - k) % every === 0);
      fmt = msTick;
    } else {
      const all = p.series.flatMap((se) => se.points.map((pt) => pt.y ?? 0));
      const max = p.y.max ?? niceMax(Math.max(1, ...all) * 1.05);
      ys = linear([0, max], [y1, y0]);
      ticks = linearTicks(max, 4);
      fmt = p.y.format ?? ((v) => String(v));
    }
    return { p, y0, y1, ys, ticks, fmt };
  });
  const plotTop = top;
  const plotBottom = layout[layout.length - 1]?.y1 ?? top;

  const toX = useCallback(
    (clientX: number) => {
      const r = svgRef.current?.getBoundingClientRect();
      if (!r) return x.domain[0];
      const px = Math.min(Math.max(clientX - r.left, marginLeft), marginLeft + plotW);
      return x.domain[0] + ((px - marginLeft) / plotW) * (x.domain[1] - x.domain[0]);
    },
    [x.domain, marginLeft, plotW],
  );

  const onPointerDown = (e: PointerEvent<SVGSVGElement>) => {
    if (!handle) return;
    (e.target as Element).setPointerCapture?.(e.pointerId);
    handle.onChange(toX(e.clientX));
  };
  const onPointerMove = (e: PointerEvent<SVGSVGElement>) => {
    if (!handle || e.buttons !== 1) return;
    handle.onChange(toX(e.clientX));
  };
  const onKey = (e: KeyboardEvent) => {
    if (!handle) return;
    const big = e.shiftKey ? 10 : 1;
    let v: number | undefined;
    if (e.key === "ArrowLeft") v = handle.x - handle.step * big;
    if (e.key === "ArrowRight") v = handle.x + handle.step * big;
    if (e.key === "Home") v = x.domain[0];
    if (e.key === "End") v = x.domain[1];
    if (v !== undefined) {
      e.preventDefault();
      handle.onChange(Math.min(Math.max(v, x.domain[0]), x.domain[1]));
    }
  };

  return (
    <figure className={s.figure} aria-label={ariaLabel}>
      <div ref={ref} className={s.box} style={{ height }}>
        {width > 0 && (
          <svg
            ref={svgRef}
            width={width}
            height={height}
            className={handle ? s.scrub : undefined}
            onPointerDown={onPointerDown}
            onPointerMove={onPointerMove}
            role="img"
            aria-label={ariaLabel}
          >
            {regions.map((r, i) => {
              const x0 = Math.max(xs(r.from), marginLeft);
              const x1 = Math.min(xs(r.to), marginLeft + plotW);
              if (x1 <= x0) return null;
              return (
                <rect
                  key={i}
                  x={x0}
                  y={plotTop}
                  width={x1 - x0}
                  height={plotBottom - plotTop}
                  fill={r.tone === "failed" ? "rgba(255,107,107,.12)" : "rgba(255,107,107,.08)"}
                />
              );
            })}
            {layout.map(({ p, y0, y1, ys, ticks, fmt }, pi) => {
              const ends = p.series.map((se) => lastPoint(se.points));
              const endY = spreadLabels(ends.map((e) => (e ? ys(e.y!) : y0)));
              return (
                <g key={pi}>
                  {p.title && (
                    <text x={marginLeft} y={y0 - 8} className={s.panelTitle}>
                      {p.title}
                    </text>
                  )}
                  {ticks.map((t) => (
                    <g key={t}>
                      <line
                        x1={marginLeft}
                        x2={marginLeft + plotW}
                        y1={ys(t)}
                        y2={ys(t)}
                        className={s.grid}
                      />
                      <text x={marginLeft - 8} y={ys(t) + 4} className={s.tickY}>
                        {fmt(t)}
                      </text>
                    </g>
                  ))}
                  {(p.thresholds ?? []).map((th) => (
                    <g key={th.label}>
                      <line
                        x1={marginLeft}
                        x2={marginLeft + plotW}
                        y1={ys(th.y)}
                        y2={ys(th.y)}
                        className={s.threshold}
                      />
                      <text
                        x={marginLeft + plotW + 8}
                        y={ys(th.y) + 4}
                        className={s.endLabel}
                        fill="var(--ink-2)"
                      >
                        {th.label}
                      </text>
                    </g>
                  ))}
                  <g clipPath={undefined}>
                    {p.series.map((se) => {
                      const st = ROLE[se.role];
                      return (
                        <path
                          key={se.id}
                          d={linePath(
                            se.points.map((pt) => ({
                              x: xs(pt.x),
                              y: pt.y === undefined ? undefined : ys(pt.y),
                            })),
                          )}
                          fill="none"
                          stroke={st.stroke}
                          strokeWidth={st.width}
                          strokeDasharray={st.dash}
                          strokeLinejoin="round"
                        />
                      );
                    })}
                  </g>
                  {p.series.map((se, i) =>
                    se.label && ends[i] ? (
                      <text
                        key={se.id}
                        x={marginLeft + plotW + 8}
                        y={(endY[i] ?? 0) + 4}
                        className={s.endLabel}
                        fill={LABEL_COLOR[se.role]}
                      >
                        {se.label}
                      </text>
                    ) : null,
                  )}
                  {p.marker && (
                    <circle
                      cx={xs(p.marker.x)}
                      cy={ys(p.marker.y)}
                      r={5}
                      fill={p.marker.tone === "failed" ? "var(--failed)" : "var(--accent)"}
                    />
                  )}
                  <line x1={marginLeft} x2={marginLeft} y1={y0} y2={y1} stroke="transparent" />
                </g>
              );
            })}
            {placeLabels(events, xs).map(({ ev, show }, i) => (
              <g key={i}>
                <line
                  x1={xs(ev.x)}
                  x2={xs(ev.x)}
                  y1={plotTop - 4}
                  y2={plotBottom}
                  stroke={ev.tone === "failed" ? "var(--failed)" : "var(--ink)"}
                  strokeWidth={1.2}
                />
                {show && (
                  <text
                    x={xs(ev.x) + (ev.tone === "failed" ? -6 : 6)}
                    y={plotTop - 10}
                    className={s.eventLabel}
                    textAnchor={ev.tone === "failed" ? "end" : "start"}
                    fill={ev.tone === "failed" ? "var(--failed)" : "var(--ink)"}
                  >
                    {ev.label}
                  </text>
                )}
              </g>
            ))}
            {x.ticks.map((t) => (
              <text key={t} x={xs(t)} y={height - 6} className={s.tickX}>
                {x.format(t)}
              </text>
            ))}
            {handle && (
              <g
                tabIndex={0}
                role="slider"
                aria-label={handle.label}
                aria-valuemin={x.domain[0]}
                aria-valuemax={x.domain[1]}
                aria-valuenow={Math.round(handle.x)}
                aria-valuetext={handle.valueText}
                onKeyDown={onKey}
                className={s.handle}
              >
                <line
                  x1={xs(handle.x)}
                  x2={xs(handle.x)}
                  y1={plotTop}
                  y2={plotBottom}
                  className={s.handleLine}
                />
                <rect
                  x={xs(handle.x) - 5}
                  y={plotBottom - 2}
                  width={10}
                  height={20}
                  rx={3}
                  className={s.handleGrip}
                />
              </g>
            )}
          </svg>
        )}
      </div>
      {table && (
        <details className={s.tableToggle}>
          <summary>Data table</summary>
          {table}
        </details>
      )}
    </figure>
  );
}
