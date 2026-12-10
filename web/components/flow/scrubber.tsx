"use client";

import { TimeChart, type ChartEvent, type Series } from "@/components/charts/time-chart";
import s from "@/components/charts/charts.module.css";
import { logDomain } from "@/lib/charts/scale";
import { clock, hhmm, msText } from "@/lib/format";
import { breakerSpans, versionChanges, type Moment } from "@/lib/live/moments";

// Answers below 0.1 ms (an open breaker's 503s) sit on the axis floor.
const FLOOR = 0.1;

/** Geometric mean over 5 seconds: per-second p99 is noisy at this scale. */
export function smoothLog(points: { x: number; y: number | undefined }[], span = 5) {
  return points.map((p, i) => {
    if (p.y === undefined) return p;
    let sum = 0;
    let n = 0;
    for (let k = Math.max(0, i - span + 1); k <= i; k++) {
      const y = points[k]!.y;
      if (y !== undefined) {
        sum += Math.log(y);
        n++;
      }
    }
    return { x: p.x, y: Math.exp(sum / n) };
  });
}

/** Minute ticks at a round step, about five across the span. */
export function timeTicks(t0: number, t1: number): number[] {
  const span = Math.max(1, t1 - t0);
  const steps = [30e3, 60e3, 120e3, 180e3, 300e3, 600e3];
  const step = steps.find((x) => span / x <= 6) ?? 900e3;
  const out: number[] = [];
  for (let t = Math.ceil(t0 / step) * step; t <= t1; t += step) out.push(t);
  return out;
}

export function Scrubber({
  moments,
  routes,
  focus,
  at,
  onScrub,
  versionTimes = [],
}: {
  versionTimes?: { t: number; version: number }[];
  moments: Moment[];
  routes: string[];
  focus?: string;
  at?: number;
  onScrub: (t: number | undefined) => void;
}) {
  if (moments.length < 2) {
    return (
      <div style={{ height: 190, display: "grid", placeItems: "center", color: "var(--ink-3)" }}>
        Collecting the first seconds of the timeline…
      </div>
    );
  }
  const t0 = moments[0]!.t;
  const t1 = moments[moments.length - 1]!.t;
  const series: Series[] = routes.map((route) => ({
    id: route,
    label: route,
    role: route === focus ? "focus" : "ink3",
    points: smoothLog(
      moments.map((m) => {
        const r = m.routes[route];
        return {
          x: m.t,
          y: r && r.count > 0 && r.p99_ms > 0 ? Math.max(r.p99_ms, FLOOR) : undefined,
        };
      }),
    ),
  }));
  // Focus series drawn last, on top.
  series.sort((a, b) => (a.role === "focus" ? 1 : 0) - (b.role === "focus" ? 1 : 0));
  const values = series.flatMap((se) => se.points.map((p) => p.y ?? 0));
  const domain = logDomain(values, FLOOR * 1000, 2);
  // Rule changes: seen in the frames, or (before the page opened) from the version list.
  const seen = versionChanges(moments);
  const changes = [
    ...seen,
    ...versionTimes.filter(
      (v) => v.t > t0 && v.t <= t1 && !seen.some((x) => x.version === v.version),
    ),
  ].sort((a, b) => a.t - b.t);
  const events: ChartEvent[] = changes.map((v) => ({
    x: v.t,
    label: `rules v${v.version}`,
    tone: "ink" as const,
  }));
  const spans = routes.flatMap((r) => breakerSpans(moments, r));
  const lastSpan = spans.sort((a, b) => b.from - a.from)[0];
  if (lastSpan) events.push({ x: lastSpan.from, label: "breaker open", tone: "failed" });
  const handleX = at ?? t1;
  const sampled = moments.filter((_, i) => i % 10 === 0 || i === moments.length - 1);

  return (
    <TimeChart
      ariaLabel={`p99 latency by route from ${clock(t0)} to ${clock(t1)}`}
      panels={[{ height: 120, y: { kind: "log", domain }, series }]}
      x={{ domain: [t0, t1], ticks: timeTicks(t0, t1), format: hhmm }}
      events={events}
      regions={spans.map((sp) => ({ from: sp.from, to: sp.to, tone: "failed" as const }))}
      handle={{
        x: handleX,
        step: 1000,
        label: "Moment drawn by the flow canvas",
        valueText: at === undefined ? "live" : clock(handleX),
        onChange: (x) => {
          const t = Math.round(x / 1000) * 1000;
          onScrub(t >= t1 ? undefined : t);
        },
      }}
      marginRight={110}
      table={
        <table className={s.dataTable}>
          <thead>
            <tr>
              <th>Time</th>
              {routes.map((r) => (
                <th key={r}>p99 {r}</th>
              ))}
            </tr>
          </thead>
          <tbody>
            {sampled.map((m) => (
              <tr key={m.t}>
                <td>{clock(m.t)}</td>
                {routes.map((r) => (
                  <td key={r}>{m.routes[r]?.count ? msText(m.routes[r]?.p99_ms) : "–"}</td>
                ))}
              </tr>
            ))}
          </tbody>
        </table>
      }
    />
  );
}
