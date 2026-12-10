import { describe, expect, it } from "vitest";
import type { RuleSet, StatsFrame } from "@/lib/api/types";
import type { Moment } from "@/lib/live/moments";
import { bandWidth, buildFlow, flowScale, laneFigures } from "./model";
import { withoutFaults } from "./pause";

const rules: RuleSet = {
  upstreams: {
    healthy: { url: "http://h" },
    flaky: { url: "http://f" },
    degrading: { url: "http://d" },
  },
  routes: [
    {
      match: { path_prefix: "/orders" },
      upstream: "healthy",
      rate_limit: { algo: "sliding_window", limit: 100, window: "1s" },
      faults: [
        { type: "delay", ms: 300, probability: 0.1 },
        { type: "status", code: 503, probability: 0.02 },
      ],
    },
    {
      match: { path_prefix: "/payments" },
      upstream: "flaky",
      breaker: { error_rate: 0.1, min_requests: 20, open_for: "10s" },
    },
  ],
};

function moment(t: number, routes: Moment["routes"], policy?: Moment["policy"]): Moment {
  return { t, source: "frame", routes, policy, rulesVersion: 42 };
}

const orders = { count: 624, errors: 12, p50_ms: 19, p99_ms: 352 };
const payments = { count: 184, errors: 180, p50_ms: 0.01, p99_ms: 0.3 };

describe("laneFigures", () => {
  it("uses measured policy figures when present", () => {
    const ms = [
      moment(
        0,
        { "/orders": orders },
        {
          source: "prometheus",
          routes: { "/orders": { limited_rps: 12, faults_rps: { delay: 61, status: 12 } } },
        },
      ),
    ];
    const f = laneFigures(ms, 0, "/orders", rules.routes[0], ms[0]!.policy);
    expect(f.limited).toBe(12);
    expect(f.held).toBe(61);
    expect(f.injected).toBe(12);
    expect(f.out).toBe(600);
    expect(f.faultsEstimated).toBe(false);
  });

  it("estimates fault figures from probabilities without measurements", () => {
    const ms = [moment(0, { "/orders": { ...orders, count: 1000 } })];
    const f = laneFigures(ms, 0, "/orders", rules.routes[0], undefined);
    expect(f.faultsEstimated).toBe(true);
    expect(f.held).toBeCloseTo(100);
    expect(f.injected).toBeCloseTo(20);
  });

  it("treats 5xx answers of an open breaker as shed and runs no faults", () => {
    const ms = [moment(0, { "/payments": { ...payments, breaker: "open" } })];
    const f = laneFigures(ms, 0, "/payments", rules.routes[1], undefined);
    expect(f.shed).toBe(180);
    expect(f.out).toBe(4);
  });

  it("prefers engine stage counts over everything else", () => {
    const ms = [
      moment(0, {
        "/orders": { ...orders, stages: { limited: 5, shed: 0, faults: { delay: 7, status: 1 } } },
      }),
    ];
    const f = laneFigures(ms, 0, "/orders", rules.routes[0], {
      source: "prometheus",
      routes: { "/orders": { limited_rps: 99 } },
    });
    expect(f.limited).toBe(5);
    expect(f.held).toBe(7);
  });

  it("smooths the rate over the last seconds", () => {
    const ms = [100, 200, 300].map((c, i) => moment(i * 1000, { "/x": { ...orders, count: c } }));
    expect(laneFigures(ms, 2, "/x", undefined, undefined).in).toBe(200);
  });
});

describe("buildFlow", () => {
  const latest: StatsFrame = {
    type: "stats",
    time: "2026-12-10T10:00:01Z",
    rules_version: 42,
    routes: [
      { route: "/orders", second: {} as never, minute: { rps: 624, p99_ms: 352 } as never },
      { route: "/payments", second: {} as never, minute: { rps: 184, p99_ms: 1 } as never },
    ],
  };
  const ms = [
    moment(
      0,
      { "/orders": orders, "/payments": { ...payments, breaker: "open" } },
      {
        source: "prometheus",
        routes: { "/orders": { limited_rps: 12, faults_rps: { delay: 61, status: 12 } } },
      },
    ),
  ];
  const model = buildFlow({ moments: ms, index: 0, rules, latest });

  it("orders lanes by rate and narrows bands at the stations that stop traffic", () => {
    expect(model.lanes.map((l) => l.route)).toEqual(["/orders", "/payments"]);
    const o = model.lanes[0]!;
    expect(o.w[0]).toBeCloseTo(624 * model.scale);
    expect(o.w[1]).toBeCloseTo(612 * model.scale);
    expect(o.w[3]).toBeCloseTo(600 * model.scale);
    expect(o.heldW).toBeGreaterThan(0);
    expect(model.lanes[1]!.open).toBe(true);
  });

  it("drains limited, shed and injected traffic into one sink per stage", () => {
    expect(model.sinks.map((s) => [s.stage, Math.round(s.rps)])).toEqual([
      ["limiter", 12],
      ["breaker", 180],
      ["faults", 12],
    ]);
    expect(model.drains.every((d) => d.path.startsWith("M"))).toBe(true);
    expect(model.totals.stopped).toBeCloseTo(204);
  });

  it("draws upstream boxes, failing for an open breaker, and idle upstreams below", () => {
    const names = model.upstreams.map((u) => [u.name, u.health]);
    expect(names).toEqual([
      ["healthy", "ok"],
      ["flaky", "failed"],
      ["degrading", "idle"],
    ]);
  });

  it("keeps the band scale within 64 px for the widest lane", () => {
    expect(flowScale(624)).toBeCloseTo(0.09);
    expect(flowScale(2000) * 2000).toBeCloseTo(64);
    expect(bandWidth(1, 0.09)).toBe(3);
    expect(bandWidth(0, 0.09)).toBe(0);
  });
});

describe("withoutFaults", () => {
  it("removes one route's faults and the version field", () => {
    const out = withoutFaults({ ...rules, version: 42 }, "/orders")!;
    expect(out.routes[0]!.faults).toBeUndefined();
    expect(out.routes[1]).toBe(rules.routes[1]);
    expect("version" in out).toBe(false);
    expect(withoutFaults(rules, "/payments")).toBeUndefined();
  });
});
