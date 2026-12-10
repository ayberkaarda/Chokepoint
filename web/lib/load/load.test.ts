import { describe, expect, it } from "vitest";
import type { RunPoint, RunReport } from "@/lib/api/types";
import fixture from "./fixtures/ramp-report.json";
import {
  chartData,
  describeScenario,
  inFlightEstimate,
  latencyDomain,
  rateAxisMax,
  momentCaption,
  momentOf,
  previousRun,
  runFigures,
  timeTicks,
  verdict,
} from "./shape";
import { around, roundStep, rowIndexAt, stepRows } from "./steps";

// A recorded 50 → 800 rps ramp on /reports against the degrading upstream.
const report = fixture as unknown as RunReport;

function point(t: number, over: Partial<RunPoint> = {}): RunPoint {
  const pct = { p50: 10, p90: 20, p95: 30, p99: 40, max: 50 };
  return {
    t,
    time: "",
    stage: 0,
    step: 0,
    offered: 100,
    sent: 100,
    missed: 0,
    late: 0,
    expired: 0,
    responses: 100,
    codes: { "2xx": 100 },
    errors: {},
    error_rate: 0,
    achieved_rps: 100,
    goodput_rps: 100,
    latency_ms: pct,
    service_ms: pct,
    ...over,
  };
}

describe("describeScenario", () => {
  it("names method, path, ramp, model and SLO", () => {
    expect(describeScenario(report.scenario)).toBe(
      "GET /reports, ramp 50 → 800 rps, open model, 40s, SLO p99 under 250 ms",
    );
  });

  it("describes steps and closed stages", () => {
    expect(
      describeScenario({
        path: "/x",
        method: "POST",
        stages: [{ model: "open", rate: 100, to_rate: 500, steps: 5, duration: "50s" }],
      }),
    ).toBe("POST /x, 5 steps 100 → 500 rps, open model, 50s");
    expect(
      describeScenario({
        path: "/x",
        stages: [{ model: "closed", concurrency: 10, to_concurrency: 50, duration: "30s" }],
      }),
    ).toBe("GET /x, 10 → 50 workers, closed model, 30s");
  });
});

describe("verdict", () => {
  it("reports the knee of a detected breaking point", () => {
    const v = verdict(report);
    expect(v.tone).toBe("failed");
    expect(v.title).toBe("Breaks at 378 rps");
    expect(v.sentence).toMatch(/^p99 crosses the 250 ms SLO at 00:17; goodput peaks at 345 rps\.$/);
  });

  it("says the run held when there is no knee and no SLO crossing", () => {
    const held: RunReport = {
      ...report,
      slo: { ...report.slo!, crossed: false },
      breaking_point: {
        ...report.breaking_point!,
        detected: false,
        knee: undefined,
        reason: "goodput kept up throughout",
      },
    };
    expect(verdict(held)).toMatchObject({ tone: "ok", title: "Held the SLO" });
  });

  it("shows running runs as running", () => {
    expect(verdict({ ...report, status: "running" }).tone).toBe("running");
  });

  it("flags low confidence with the engine's reason", () => {
    const low: RunReport = {
      ...report,
      breaking_point: {
        ...report.breaking_point!,
        confidence: "low",
        reason: "target degraded over time",
      },
    };
    expect(verdict(low)).toMatchObject({
      tone: "waiting",
      sentence: "Low confidence: target degraded over time",
    });
  });
});

describe("runFigures", () => {
  it("takes sustainable and peak from the breaking point and errors after the knee", () => {
    const f = runFigures(report);
    expect(f.maxSustainable).toBe(341);
    expect(f.peakAchieved).toBe(345);
    expect(f.p99End).toBeGreaterThan(1000);
    expect(f.errorsAfterBreak).toBeGreaterThan(0.5);
    expect(f.errorsAfterBreak).toBeLessThanOrEqual(1);
  });
});

describe("chartData and ticks", () => {
  it("has one point per second and no p99 for seconds without answers", () => {
    const c = chartData(report);
    expect(c.achieved).toHaveLength(report.series.length);
    // Offered stops with the plan; later seconds carry only late answers.
    expect(c.planned).toBe(40);
    expect(c.offered.every((p) => p.x < 40)).toBe(true);
    const silent = report.series.findIndex((p) => p.responses === 0);
    if (silent >= 0) expect(c.p99[silent]!.y).toBeUndefined();
    expect(c.duration).toBeGreaterThanOrEqual(40);
  });

  it("bounds the axes tightly", () => {
    expect(rateAxisMax(525)).toBe(600);
    expect(rateAxisMax(840)).toBe(1000);
    expect(latencyDomain([12, 10_001], 250)).toEqual([10, 10_001 * 1.3]);
    expect(latencyDomain([], undefined)).toEqual([1, 1000]);
  });

  it("picks round tick steps", () => {
    expect(timeTicks(40)).toEqual([0, 10, 20, 30, 40]);
    expect(timeTicks(600)).toEqual([0, 120, 240, 360, 480, 600]);
  });
});

describe("in-flight estimate", () => {
  it("is the send rate times the median service time, capped", () => {
    expect(
      inFlightEstimate(
        point(0, { sent: 200, service_ms: { p50: 50, p90: 0, p95: 0, p99: 0, max: 0 } }),
        1000,
      ),
    ).toBe(10);
    expect(
      inFlightEstimate(
        point(0, { sent: 400, service_ms: { p50: 5000, p90: 0, p95: 0, p99: 0, max: 0 } }),
        1000,
      ),
    ).toBe(1000);
  });

  it("builds the moment and caption at a second", () => {
    const m = momentOf(report, 20)!;
    expect(m.t).toBe(20);
    expect(m.inFlight).toBe(1000);
    expect(m.overSlo).toBe(true);
    expect(momentCaption(m)).toMatch(/in-flight cap of 1000 is reached at 00:20/);
    const early = momentOf(report, 3)!;
    expect(early.overSlo).toBe(false);
    expect(momentCaption(early)).toMatch(/keeps up/);
    expect(momentCaption({ ...early, offered: 0 })).toMatch(/^Nothing was offered at 00:03/);
  });
});

describe("stepRows", () => {
  it("bins a linear ramp by round offered-rate steps", () => {
    const rows = stepRows(report);
    expect(rows.length).toBeGreaterThan(10);
    const widths = new Set(rows.slice(1).map((r, i) => r.offered - rows[i]!.offered));
    for (const w of widths) expect(w % 25).toBe(0);
    const knee = rowIndexAt(rows, report.breaking_point!.knee!.second);
    expect(rows[knee]!.offered).toBeLessThanOrEqual(378);
    expect(rows[knee]!.offered + 25).toBeGreaterThan(378);
    expect(rows[knee]!.overSlo).toBe(true);
    expect(rows[0]!.overSlo).toBe(false);
  });

  it("groups stepped runs by phase", () => {
    const series = [0, 1, 2, 3, 4, 5].map((t) =>
      point(t, { step: Math.floor(t / 2), offered: 100 + 100 * Math.floor(t / 2) }),
    );
    series[5] = point(5, {
      step: 2,
      offered: 300,
      latency_ms: { p50: 1, p90: 1, p95: 300, p99: 900, max: 900 },
    });
    const r = {
      ...report,
      slo: { ...report.slo!, latency_ms: 250 },
      series,
      stages: [0, 1, 2].map((step) => ({
        stage: 0,
        step,
        model: "open" as const,
        start_s: step * 2,
        rate: 100 + 100 * step,
        summary: report.summary,
      })),
    };
    const rows = stepRows(r);
    expect(rows.map((x) => x.offered)).toEqual([100, 200, 300]);
    expect(rows[2]).toMatchObject({ p99: 900, overSlo: true, fromT: 4, toT: 5 });
  });

  it("takes rows around a centre, clamped", () => {
    const rows = stepRows(report);
    expect(around(rows, 0)).toHaveLength(7);
    expect(around(rows, 0)[0]).toBe(rows[0]);
    expect(around(rows, rows.length - 1).at(-1)).toBe(rows.at(-1));
    expect(around(rows.slice(0, 3), 1)).toHaveLength(3);
  });

  it("rounds bin widths", () => {
    expect(roundStep(26.7)).toBe(50);
    expect(roundStep(25)).toBe(25);
    expect(roundStep(13)).toBe(20);
    expect(roundStep(0.3)).toBe(0.5);
  });
});

describe("previousRun", () => {
  const runs = [
    { id: "c", path: "/reports", status: "running" },
    { id: "b", path: "/other", status: "completed" },
    { id: "a", path: "/reports", status: "completed" },
  ];
  it("prefers an older finished run on the same path", () => {
    expect(previousRun(runs, "c")?.id).toBe("a");
    expect(previousRun(runs, "b")?.id).toBe("a");
    expect(previousRun(runs, "a")).toBeUndefined();
  });
});
