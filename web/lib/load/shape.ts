// Data shaping for the load run screen: scenario sentence, verdict, figures,
// chart series and the pipeline estimate at one second of a run.

import type { RunPoint, RunReport, Scenario } from "@/lib/api/types";
import { msText, rps } from "@/lib/format";

/** "GET /reports, ramp 50 → 800 rps, open model, SLO p99 under 250 ms". */
export function describeScenario(s: Scenario): string {
  const parts = [`${s.method ?? "GET"} ${s.path}`];
  const stages = s.stages ?? [];
  if (stages.length === 1) {
    const st = stages[0]!;
    if (st.model === "open") {
      if (st.to_rate !== undefined && st.to_rate !== st.rate) {
        parts.push(
          st.steps
            ? `${st.steps} steps ${st.rate} → ${st.to_rate} rps`
            : `ramp ${st.rate} → ${st.to_rate} rps`,
        );
      } else {
        parts.push(`${st.rate} rps constant`);
      }
      parts.push(`open model, ${st.duration}`);
    } else {
      const c =
        st.to_concurrency !== undefined && st.to_concurrency !== st.concurrency
          ? `${st.concurrency} → ${st.to_concurrency} workers`
          : `${st.concurrency} workers`;
      parts.push(`${c}, closed model, ${st.duration}`);
    }
  } else if (stages.length > 1) {
    parts.push(`${stages.length} stages`);
  }
  if (s.slo) parts.push(`SLO p${s.slo.percentile ?? 99} under ${msText(s.slo.latency_ms)}`);
  return parts.join(", ");
}

export type VerdictTone = "failed" | "ok" | "waiting" | "running" | "neutral";

export interface Verdict {
  tone: VerdictTone;
  title: string;
  sentence: string;
}

/** The inspector's verdict: where the target breaks, or that it held. */
export function verdict(r: RunReport): Verdict {
  const bp = r.breaking_point;
  const slo = r.slo;
  const sloText = slo ? `p${slo.percentile} ${msText(slo.latency_ms)}` : undefined;
  if (r.status === "running") {
    return {
      tone: "running",
      title: "Running",
      sentence: `Offered ${rps(r.progress?.offered_rps)} rps, achieved ${rps(
        r.progress?.achieved_rps,
      )} rps in the last second.`,
    };
  }
  if (bp?.detected && bp.knee) {
    const k = bp.knee;
    const crossing =
      slo?.crossed && slo.second !== undefined
        ? `p${slo.percentile} crosses the ${msText(slo.latency_ms)} SLO at ${mmssOf(slo.second)}`
        : `goodput falls behind the offered rate at ${mmssOf(k.second)}`;
    return {
      tone: bp.confidence === "low" ? "waiting" : "failed",
      title: `Breaks at ${rps(k.offered_rps)} rps`,
      sentence:
        bp.confidence === "low"
          ? `Low confidence: ${bp.reason}`
          : `${capitalize(crossing)}; goodput peaks at ${rps(bp.peak_goodput_rps)} rps.`,
    };
  }
  if (slo?.crossed) {
    return {
      tone: "failed",
      title: `SLO broken at ${rps(slo.offered_rps)} rps`,
      sentence: `${sloText} went above the objective at ${mmssOf(slo.second ?? 0)}; no throughput knee was found (${bp?.reason ?? "no breaking-point data"}).`,
    };
  }
  if (bp?.unstable) {
    return { tone: "waiting", title: "Unstable", sentence: bp.reason };
  }
  return {
    tone: "ok",
    title: slo ? "Held the SLO" : "Kept up",
    sentence: bp?.reason
      ? capitalize(bp.reason) + "."
      : `Goodput kept up with the offered rate${sloText ? ` and ${sloText} stayed within the objective` : ""}.`,
  };
}

function capitalize(s: string): string {
  // Percentile names stay lower case ("p99 crosses …").
  if (!s || /^p\d/.test(s)) return s;
  return s[0]!.toUpperCase() + s.slice(1);
}

function mmssOf(s: number): string {
  const m = Math.floor(s / 60);
  return `${String(m).padStart(2, "0")}:${String(Math.floor(s % 60)).padStart(2, "0")}`;
}

export interface RunFigures {
  maxSustainable?: number;
  peakAchieved?: number;
  p99End?: number;
  errorsAfterBreak?: number;
}

/** The inspector's four figures. */
export function runFigures(r: RunReport): RunFigures {
  const bp = r.breaking_point;
  const series = r.series ?? [];
  const withAnswers = series.filter((p) => p.responses > 0);
  const last = withAnswers[withAnswers.length - 1];
  const kneeT = bp?.knee?.second;
  let errorsAfterBreak: number | undefined;
  if (kneeT !== undefined) {
    let errs = 0;
    let total = 0;
    for (const p of series) {
      if (p.t < kneeT) continue;
      errs += p.error_rate * (p.responses + p.missed);
      total += p.responses + p.missed;
    }
    errorsAfterBreak = total > 0 ? errs / total : 0;
  }
  const peak =
    bp?.peak_goodput_rps ??
    (series.length ? Math.max(...series.map((p) => p.goodput_rps ?? p.achieved_rps)) : undefined);
  return {
    maxSustainable: bp?.sustainable?.found ? bp.sustainable.max_rps : undefined,
    peakAchieved: peak,
    p99End: last?.latency_ms.p99,
    errorsAfterBreak,
  };
}

export interface ChartData {
  offered: { x: number; y: number | undefined }[];
  achieved: { x: number; y: number | undefined }[];
  goodput: { x: number; y: number | undefined }[];
  p99: { x: number; y: number | undefined }[];
  /** Chart width in seconds: the plan, or later when late answers arrived. */
  duration: number;
  /** Planned duration of the run's stages. */
  planned: number;
}

/** Per-second series for the run chart; seconds without answers have no p99. */
export function chartData(r: RunReport): ChartData {
  const series = r.series ?? [];
  const lastT = series.length ? series[series.length - 1]!.t + 1 : 0;
  const planned = r.progress?.duration_s || r.summary?.duration_s || lastT;
  return {
    // Seconds after the plan carry only late answers: nothing was offered.
    offered: series.filter((p) => p.t < planned).map((p) => ({ x: p.t, y: p.offered })),
    achieved: series.map((p) => ({ x: p.t, y: p.achieved_rps })),
    goodput: series.map((p) => ({ x: p.t, y: p.goodput_rps })),
    p99: series.map((p) => ({ x: p.t, y: p.responses > 0 ? p.latency_ms.p99 : undefined })),
    duration: Math.max(planned, lastT, 1),
    planned: Math.max(planned, 1),
  };
}

/** Round tick step for an elapsed-seconds axis (about six ticks). */
export function timeTicks(duration: number): number[] {
  const steps = [5, 10, 15, 20, 30, 60, 120, 300, 600, 900, 1800];
  const step = steps.find((s) => duration / s <= 6) ?? 3600;
  const out: number[] = [];
  for (let t = 0; t <= duration + 1e-9; t += step) out.push(t);
  return out;
}

export interface PipelineMoment {
  t: number;
  offered: number;
  achieved: number;
  /** Requests in flight, estimated by Little's law (rate × service time). */
  inFlight: number;
  /** In-flight cap of the scenario. */
  cap: number;
  /** Sends that left more than 10 ms after their intended time. */
  late: number;
  missed: number;
  p99?: number;
  overSlo: boolean;
}

/**
 * In flight ≈ send rate × median service time (Little's law), capped. Sends,
 * not answers: a request that times out is in flight for its whole timeout.
 */
export function inFlightEstimate(p: RunPoint, cap: number): number {
  const service = p.service_ms?.p50 ?? p.latency_ms.p50;
  const n = (p.sent * service) / 1000;
  return Math.max(0, Math.min(cap, Math.round(n)));
}

export function momentOf(r: RunReport, t: number | undefined): PipelineMoment | undefined {
  const series = r.series ?? [];
  if (series.length === 0) return undefined;
  const p =
    t === undefined
      ? series[series.length - 1]!
      : (series.reduce((best, q) => (Math.abs(q.t - t) < Math.abs(best.t - t) ? q : best)) ??
        series[0]!);
  const cap = r.scenario.max_in_flight ?? 1000;
  const p99 = p.responses > 0 ? p.latency_ms.p99 : undefined;
  return {
    t: p.t,
    offered: p.offered,
    achieved: p.achieved_rps,
    inFlight: inFlightEstimate(p, cap),
    cap,
    late: p.late,
    missed: p.missed,
    p99,
    overSlo: r.slo !== undefined && p99 !== undefined && p99 > r.slo.latency_ms,
  };
}

/** The sentence under the pipeline. */
export function momentCaption(m: PipelineMoment): string {
  const at = mmssOf(m.t);
  if (m.offered === 0)
    return `Nothing was offered at ${at}; answers to earlier sends are still arriving.`;
  if (m.inFlight >= m.cap * 0.95)
    return `The in-flight cap of ${m.cap} is reached at ${at}. New sends wait in the queue; ${m.late} left late.`;
  if (m.late > 0 || m.missed > 0)
    return `At ${at}, ${m.late} sends left late${m.missed ? ` and ${m.missed} were missed` : ""}; p99 ${msText(m.p99)}.`;
  if (m.overSlo) return `At ${at} every send leaves on time, but p99 is ${msText(m.p99)}.`;
  return `At ${at} the target keeps up: ${rps(m.achieved)} of ${rps(m.offered)} rps answered, p99 ${msText(m.p99)}.`;
}

/** The run to compare with: the newest older run on the same path, else the newest older run. */
export function previousRun<T extends { id: string; path: string; status: string }>(
  runs: T[],
  id: string,
): T | undefined {
  const i = runs.findIndex((r) => r.id === id);
  if (i < 0) return undefined;
  const older = runs.slice(i + 1).filter((r) => r.status !== "running");
  const self = runs[i]!;
  return older.find((r) => r.path === self.path) ?? older[0];
}

/** Upper bound for the throughput axis: 1, 1.2, 1.5, 2, 2.5, 3, 4, 5, 6, 8 × 10^n. */
export function rateAxisMax(v: number): number {
  if (!(v > 0)) return 10;
  const p = 10 ** Math.floor(Math.log10(v));
  for (const m of [1, 1.2, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10]) if (m * p >= v) return m * p;
  return 10 * p;
}

/** Log domain for p99: a decade below the fastest second to a little above the slowest. */
export function latencyDomain(values: number[], slo?: number): [number, number] {
  const pos = values.filter((v) => v > 0 && Number.isFinite(v)).concat(slo ? [slo] : []);
  if (pos.length === 0) return [1, 1000];
  const lo = Math.max(0.1, 10 ** Math.floor(Math.log10(Math.min(...pos))));
  const hi = Math.max(Math.max(...pos) * 1.3, lo * 100);
  return [lo, hi];
}
