import { describe, expect, it } from "vitest";
import {
  bucketPercentile,
  linePath,
  log,
  logTicks,
  mergeBuckets,
  niceMax,
  rebinLog,
} from "./scale";

describe("scales", () => {
  it("maps log values and clamps at the domain start", () => {
    const s = log([1, 1000], [0, 300]);
    expect(s(10)).toBeCloseTo(100);
    expect(s(0)).toBe(0);
  });

  it("picks nice maxima and decade ticks", () => {
    expect(niceMax(624)).toBe(1000);
    expect(niceMax(180)).toBe(200);
    expect(niceMax(230)).toBe(250);
    expect(logTicks([4, 1000])).toEqual([10, 100, 1000]);
  });

  it("breaks lines at missing values", () => {
    expect(
      linePath([
        { x: 0, y: 1 },
        { x: 1, y: undefined },
        { x: 2, y: 3 },
        { x: 3, y: 4 },
      ]),
    ).toBe("M0.0 1.0M2.0 3.0L3.0 4.0");
  });
});

describe("histogram re-binning", () => {
  it("keeps the total count and puts counts in the right bins", () => {
    const buckets = [
      { le_ms: 10, count: 50 },
      { le_ms: 20, count: 30 },
      { le_ms: 400, count: 20 },
    ];
    const bins = rebinLog(buckets, 1, 1000, 30);
    const total = bins.reduce((a, b) => a + b.count, 0);
    expect(total).toBeCloseTo(100);
    // Nothing above 400 ms.
    expect(bins.filter((b) => b.lo >= 400).reduce((a, b) => a + b.count, 0)).toBeCloseTo(0);
  });

  it("puts values outside the range into the edge bins", () => {
    const bins = rebinLog(
      [
        { le_ms: 0.01, count: 5 },
        { le_ms: 5000, count: 5 },
      ],
      1,
      1000,
      10,
    );
    expect(bins[0]!.count).toBeGreaterThan(4.9);
    expect(bins[9]!.count).toBeGreaterThan(0);
  });

  it("merges bucket lists and reads percentiles", () => {
    const merged = mergeBuckets([
      [{ le_ms: 1, count: 10 }],
      [
        { le_ms: 1, count: 80 },
        { le_ms: 100, count: 10 },
      ],
    ]);
    expect(merged).toEqual([
      { le_ms: 1, count: 90 },
      { le_ms: 100, count: 10 },
    ]);
    expect(bucketPercentile(merged, 50)!).toBeLessThanOrEqual(1);
    expect(bucketPercentile(merged, 99)!).toBeGreaterThan(1);
    expect(bucketPercentile([], 99)).toBeUndefined();
  });
});
