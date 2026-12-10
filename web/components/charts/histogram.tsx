"use client";

import type { Bucket } from "@/lib/api/types";
import { linear, log, logTicks, msTick, rebinLog } from "@/lib/charts/scale";
import { msText } from "@/lib/format";
import s from "./charts.module.css";
import { useWidth } from "./use-width";

export interface HistogramProps {
  buckets: Bucket[];
  p50?: number;
  p99?: number;
  /** Latencies at or above this (ms) are attributed to a fault and drawn in accent. */
  faultFrom?: number;
  faultLabel?: string;
  height?: number;
  bins?: number;
  /** Halo colour behind labels: the ground the chart sits on. */
  ground?: "bg" | "panel";
  ariaLabel: string;
}

/** Domain in whole decades around the non-empty buckets (at least 2 decades). */
export function histogramDomain(buckets: Bucket[]): [number, number] {
  const nonEmpty = buckets.filter((b) => b.count > 0);
  if (nonEmpty.length === 0) return [1, 1000];
  let prev = 0;
  let first = Infinity;
  for (const b of buckets) {
    if (b.count > 0) {
      first = Math.min(first, prev > 0 ? prev : b.le_ms / 2);
    }
    prev = b.le_ms;
  }
  const last = nonEmpty[nonEmpty.length - 1]!.le_ms;
  let lo = 10 ** Math.floor(Math.log10(Math.max(first, 0.001)));
  let hi = 10 ** Math.ceil(Math.log10(last));
  if (hi / lo < 100) {
    // Widen toward the side with more room so the shape stays centred.
    if (lo >= 1) lo /= 10;
    else hi *= 10;
    if (hi / lo < 100) hi *= 10;
  }
  return [lo, hi];
}

function labelAnchor(x: number, width: number, room: number) {
  if (x > width - room / 2) return "end";
  if (x < room / 2) return "start";
  return "middle";
}

export function Histogram({
  buckets,
  p50,
  p99,
  faultFrom,
  faultLabel,
  height = 150,
  bins = 48,
  ground = "bg",
  ariaLabel,
}: HistogramProps) {
  const [ref, width] = useWidth<HTMLDivElement>();
  const domain = histogramDomain(buckets);
  const data = rebinLog(buckets, domain[0], domain[1], bins);
  const max = Math.max(1, ...data.map((d) => d.count));
  const top = 28;
  const bottom = 22;
  const plotH = height - top - bottom;
  const xs = log(domain, [0, Math.max(1, width)]);
  const ys = linear([0, max], [top + plotH, top]);
  const bw = width / bins;
  const total = buckets.reduce((a, b) => a + b.count, 0);
  const halo = ground === "panel" ? "var(--panel)" : "var(--bg)";
  const faultShare =
    faultFrom !== undefined && total > 0
      ? data.filter((d) => d.lo >= faultFrom).reduce((a, d) => a + d.count, 0) / total
      : 0;
  // p50 and p99 labels close together are pushed apart (left / right).
  const close = p50 !== undefined && p99 !== undefined && Math.abs(xs(p99) - xs(p50)) < 90;
  const faultBins = data.filter(
    (d) => faultFrom !== undefined && d.lo >= faultFrom && d.count > max * 0.02,
  );
  const faultPeak = faultBins.sort((a, b) => b.count - a.count)[0];

  return (
    <figure className={s.figure} style={{ ["--halo" as string]: halo }}>
      <div ref={ref} className={s.box} style={{ height }}>
        {width > 0 && (
          <svg width={width} height={height} role="img" aria-label={ariaLabel}>
            <line
              x1={0}
              x2={width}
              y1={top + plotH + 0.5}
              y2={top + plotH + 0.5}
              className={s.grid}
            />
            {data.map((d, i) => {
              if (d.count <= 0) return null;
              const h = Math.max(1, top + plotH - ys(d.count));
              const fault = faultFrom !== undefined && d.lo >= faultFrom;
              return (
                <rect
                  key={i}
                  x={i * bw + 0.5}
                  y={top + plotH - h}
                  width={Math.max(1, bw - 1.5)}
                  height={h}
                  rx={1}
                  fill={fault ? "var(--accent)" : "var(--band)"}
                />
              );
            })}
            {[p50, p99].map((v, k) =>
              v !== undefined && v > 0 ? (
                <line
                  key={k}
                  x1={xs(v)}
                  x2={xs(v)}
                  y1={top - 8}
                  y2={top + plotH}
                  stroke="var(--ink)"
                  strokeWidth={1}
                  strokeDasharray="3 3"
                />
              ) : null,
            )}
            {(close
              ? [
                  {
                    x: (xs(p50!) + xs(p99!)) / 2,
                    text: `p50 ${msText(p50)} · p99 ${msText(p99)}`,
                  },
                ]
              : [
                  { x: p50 ? xs(p50) : undefined, text: `p50 ${msText(p50)}` },
                  { x: p99 ? xs(p99) : undefined, text: `p99 ${msText(p99)}` },
                ]
            ).map((l) =>
              l.x !== undefined ? (
                <text
                  key={l.text}
                  x={Math.min(Math.max(l.x, 0), width)}
                  y={top - 12}
                  className={s.histLabel}
                  fill="var(--ink)"
                  textAnchor={labelAnchor(l.x, width, close ? 130 : 60)}
                >
                  {l.text}
                </text>
              ) : null,
            )}
            {faultPeak && faultLabel && (
              <text
                x={Math.min(xs(faultPeak.lo), width - 4)}
                y={Math.max(top + 14, ys(faultPeak.count) - 10)}
                className={s.histLabel}
                fill="var(--accent)"
                textAnchor="end"
              >
                {faultLabel}
                {faultShare > 0 ? `, ${Math.round(faultShare * 100)}%` : ""}
              </text>
            )}
            {logTicks(domain).map((t) => (
              <text
                key={t}
                x={xs(t)}
                y={height - 4}
                className={s.tickX}
                textAnchor={xs(t) < 20 ? "start" : xs(t) > width - 20 ? "end" : "middle"}
              >
                {msTick(t)}
              </text>
            ))}
          </svg>
        )}
      </div>
    </figure>
  );
}
