"use client";

import { TimeChart, type ChartEvent, type Panel } from "@/components/charts/time-chart";
import chartStyles from "@/components/charts/charts.module.css";
import type { RunReport } from "@/lib/api/types";
import { mmss, msText, rps } from "@/lib/format";
import { chartData, latencyDomain, rateAxisMax, timeTicks } from "@/lib/load/shape";

/**
 * Throughput (linear) above, p99 (log) below, one shared time axis. The
 * chart is the run's scrubber: its handle picks the second drawn above.
 */
export function RunChart({
  report,
  t,
  onChange,
}: {
  report: RunReport;
  t: number;
  onChange: (t: number) => void;
}) {
  const c = chartData(report);
  const slo = report.slo;
  const bp = report.breaking_point;
  const knee = bp?.detected ? bp.knee : undefined;
  const series = report.series ?? [];
  // End labels describe the last planned second, not the late answers after it.
  const inPlan = series.filter((p) => p.t < c.planned);
  const last = inPlan[inPlan.length - 1] ?? series[series.length - 1];
  const lastAnswered = [...series].reverse().find((p) => p.responses > 0);
  const p99Values = c.p99.map((p) => p.y ?? 0);
  const kneePoint = knee ? series.find((p) => p.t === knee.second) : undefined;

  const panels: Panel[] = [
    {
      height: 150,
      title: "Throughput, rps",
      y: {
        kind: "linear",
        max: rateAxisMax(
          Math.max(1, ...series.map((p) => Math.max(p.offered, p.achieved_rps))) * 1.05,
        ),
        format: (v) => rps(v),
      },
      series: [
        {
          id: "offered",
          role: "offered",
          label: last ? `offered ${rps(last.offered)}` : "offered",
          points: c.offered,
        },
        {
          id: "achieved",
          role: "ink",
          label: last ? `achieved ${rps(last.achieved_rps)}` : "achieved",
          points: c.achieved,
        },
      ],
    },
    {
      height: 130,
      title: "p99, log scale",
      y: { kind: "log", domain: latencyDomain(p99Values, slo?.latency_ms) },
      series: [
        {
          id: "p99",
          role: "focus",
          label: lastAnswered ? `p99 ${msText(lastAnswered.latency_ms.p99)}` : "p99",
          points: c.p99,
        },
      ],
      thresholds: slo ? [{ y: slo.latency_ms, label: `SLO ${msText(slo.latency_ms)}` }] : [],
      marker:
        slo?.crossed && slo.second !== undefined && slo.value_ms !== undefined
          ? { x: slo.second, y: slo.value_ms, tone: "failed" }
          : undefined,
    },
  ];

  const events: ChartEvent[] = knee
    ? [
        {
          x: knee.second,
          tone: "failed",
          label: `Breaking point ${mmss(knee.second)}, ${rps(knee.offered_rps)} rps offered${
            kneePoint && kneePoint.responses > 0 ? `, p99 ${msText(kneePoint.latency_ms.p99)}` : ""
          }`,
        },
      ]
    : [];

  const at = series.find((p) => p.t === Math.round(t));
  return (
    <TimeChart
      ariaLabel={`Load run over ${mmss(c.duration)}: offered and achieved rate, and p99 latency${
        knee ? `; breaking point at ${mmss(knee.second)}, ${rps(knee.offered_rps)} rps offered` : ""
      }`}
      panels={panels}
      x={{ domain: [0, c.duration], ticks: timeTicks(c.duration), format: mmss }}
      events={events}
      regions={knee ? [{ from: knee.second, to: c.duration, tone: "failedSoft" }] : []}
      handle={{
        x: t,
        step: 1,
        label: "Moment of the run",
        valueText: at
          ? `${mmss(at.t)}, ${rps(at.offered)} rps offered, ${rps(at.achieved_rps)} achieved`
          : mmss(t),
        onChange: (v) => onChange(Math.round(v)),
      }}
      marginRight={120}
      table={
        <table className={chartStyles.dataTable}>
          <caption className="sr-only">Per-second figures of the run</caption>
          <thead>
            <tr>
              <th scope="col">Second</th>
              <th scope="col">Offered</th>
              <th scope="col">Achieved</th>
              <th scope="col">Goodput</th>
              <th scope="col">p99</th>
              <th scope="col">Errors</th>
            </tr>
          </thead>
          <tbody>
            {series.map((p) => (
              <tr key={p.t}>
                <td>{mmss(p.t)}</td>
                <td>{rps(p.offered)}</td>
                <td>{rps(p.achieved_rps)}</td>
                <td>{rps(p.goodput_rps)}</td>
                <td>{p.responses > 0 ? msText(p.latency_ms.p99) : "–"}</td>
                <td>{(p.error_rate * 100).toFixed(1)}%</td>
              </tr>
            ))}
          </tbody>
        </table>
      }
    />
  );
}
