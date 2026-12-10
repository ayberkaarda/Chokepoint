import { describe, expect, it } from "vitest";
import { enrichFrame } from "./live";
import { foldPolicy } from "./policy";

const vec = (rows: [Record<string, string>, string][]) => ({
  status: "success",
  data: { result: rows.map(([metric, v]) => ({ metric, value: [0, v] as [number, string] })) },
});

describe("foldPolicy", () => {
  it("folds Prometheus vectors into per-route figures", () => {
    const routes = foldPolicy({
      limited: vec([[{ route: "/orders" }, "12.5"]]),
      faults: vec([
        [{ route: "/orders", type: "delay" }, "61"],
        [{ route: "/orders", type: "status" }, "12"],
        [{ route: "/orders", type: "bogus" }, "1"],
      ]),
      breaker: vec([
        [{ route: "/payments" }, "1"],
        [{ route: "/orders" }, "0"],
        [{ route: "/x" }, "7"],
      ]),
      hedges: vec([[{ route: "/catalog", outcome: "won" }, "2"]]),
      retries: vec([[{ route: "/catalog" }, "NaN"]]),
    });
    expect(routes["/orders"]).toEqual({
      limited_rps: 12.5,
      faults_rps: { delay: 61, status: 12 },
      breaker: "closed",
    });
    expect(routes["/payments"]!.breaker).toBe("open");
    expect(routes["/x"]).toBeUndefined();
    expect(routes["/catalog"]).toEqual({ hedges_rps: { won: 2 } });
  });
});

describe("enrichFrame", () => {
  it("adds policy to stats frames and drops anything else", () => {
    const p = { source: "none" as const, routes: {} };
    expect(JSON.parse(enrichFrame('{"type":"stats","routes":[]}', p)!).policy).toEqual(p);
    expect(enrichFrame('{"type":"other"}', p)).toBeNull();
    expect(enrichFrame("not json", p)).toBeNull();
    expect(enrichFrame("null", p)).toBeNull();
  });
});
