import { describe, expect, it } from "vitest";
import type { StatsFrame } from "@/lib/api/types";
import {
  backfillSeries,
  breakerSpans,
  frameSecond,
  momentAt,
  momentFromFrame,
  upsertMoment,
  versionChanges,
  type Moment,
} from "./moments";

const snap = (count: number) => ({
  route: "/a",
  window_s: 1,
  count,
  errors: 0,
  rps: count,
  error_rate: 0,
  p50_ms: 1,
  p95_ms: 2,
  p99_ms: 3,
  max_ms: 4,
  buckets: [],
  codes: {},
});

const frame = (time: string, count: number, version = 1): StatsFrame => ({
  type: "stats",
  time,
  rules_version: version,
  routes: [{ route: "/a", second: snap(count), minute: snap(count * 60) }],
});

describe("moments", () => {
  it('keeps a route labelled "__proto__" as its own entry', () => {
    const f = frame("2026-12-10T10:00:03.05Z", 3);
    f.routes = [
      { ...f.routes[0]!, route: "__proto__" },
      { ...f.routes[0]!, route: "constructor" },
    ];
    const m = momentFromFrame(f);
    expect(Object.getPrototypeOf(m.routes)).toBe(Object.prototype);
    expect(Object.keys(m.routes).sort()).toEqual(["__proto__", "constructor"]);
    expect(Object.getOwnPropertyDescriptor(m.routes, "__proto__")!.value.count).toBe(3);
  });

  it("dates a frame to the second that just ended", () => {
    expect(frameSecond(frame("2026-12-10T10:15:02.050Z", 1))).toBe(
      Date.parse("2026-12-10T10:15:01Z"),
    );
  });

  it("keeps moments sorted, replaces the same second, and bounds the list", () => {
    let list: Moment[] = [];
    list = upsertMoment(list, momentFromFrame(frame("2026-12-10T10:00:03.05Z", 3)), 3);
    list = upsertMoment(list, momentFromFrame(frame("2026-12-10T10:00:02.05Z", 2)), 3);
    list = upsertMoment(list, momentFromFrame(frame("2026-12-10T10:00:03.05Z", 30)), 3);
    expect(list.map((m) => m.routes["/a"]!.count)).toEqual([2, 30]);
    list = upsertMoment(list, momentFromFrame(frame("2026-12-10T10:00:04.05Z", 4)), 3);
    list = upsertMoment(list, momentFromFrame(frame("2026-12-10T10:00:05.05Z", 5)), 3);
    expect(list.map((m) => m.routes["/a"]!.count)).toEqual([30, 4, 5]);
  });

  it("backfills series points without overwriting live frames", () => {
    let list = upsertMoment([], momentFromFrame(frame("2026-12-10T10:00:02.05Z", 99)));
    list = backfillSeries(list, "/a", [
      { time: "2026-12-10T10:00:00Z", count: 1, errors: 0, p50_ms: 1, p99_ms: 2 },
      { time: "2026-12-10T10:00:01Z", count: 7, errors: 0, p50_ms: 1, p99_ms: 2 },
    ]);
    expect(list.map((m) => [m.source, m.routes["/a"]!.count])).toEqual([
      ["series", 1],
      ["frame", 99],
    ]);
    list = backfillSeries(list, "/b", [
      { time: "2026-12-10T10:00:00Z", count: 5, errors: 0, p50_ms: 1, p99_ms: 2 },
    ]);
    expect(list[0]!.routes["/b"]!.count).toBe(5);
    expect(list[0]!.routes["/a"]!.count).toBe(1);
  });

  it("finds the moment at or before a time", () => {
    const list = [0, 1000, 2000].map((t) => ({ t, source: "frame" as const, routes: {} }));
    expect(momentAt(list, 1500)!.t).toBe(1000);
    expect(momentAt(list)!.t).toBe(2000);
    expect(momentAt(list, -5)!.t).toBe(0);
    expect(momentAt([], 1)).toBeUndefined();
  });

  it("finds breaker-open spans and rule version changes", () => {
    const states = ["closed", "open", "open", "closed", "open"] as const;
    const list: Moment[] = states.map((b, i) => ({
      t: i * 1000,
      source: "frame",
      rulesVersion: i < 3 ? 1 : 2,
      routes: { "/p": { count: 1, errors: 0, p50_ms: 1, p99_ms: 1, breaker: b } },
    }));
    expect(breakerSpans(list, "/p")).toEqual([
      { from: 1000, to: 3000 },
      { from: 4000, to: 5000 },
    ]);
    expect(versionChanges(list)).toEqual([{ t: 3000, version: 2 }]);
  });
});
