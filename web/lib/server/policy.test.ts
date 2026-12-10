import { afterEach, describe, expect, it } from "vitest";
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

describe("foldPolicy with hostile route labels", () => {
  const polluted = ["limited_rps", "breaker", "retries_rps", "faults_rps", "hedges_rps"];
  afterEach(() => {
    // Undo any pollution so a failure here cannot leak into other tests.
    for (const k of polluted) delete (Object.prototype as Record<string, unknown>)[k];
  });

  it('keeps route="__proto__" as an ordinary route and leaves Object.prototype alone', () => {
    const routes = foldPolicy({
      limited: vec([[{ route: "__proto__" }, "3"]]),
      breaker: vec([[{ route: "__proto__" }, "1"]]),
      faults: vec([[{ route: "constructor", type: "drop" }, "2"]]),
    });
    for (const k of polluted)
      expect(Object.prototype.hasOwnProperty.call(Object.prototype, k)).toBe(false);
    expect(({} as Record<string, unknown>).limited_rps).toBeUndefined();
    expect(Object.getPrototypeOf(routes)).toBe(Object.prototype);
    expect(Object.keys(routes).sort()).toEqual(["__proto__", "constructor"]);
    expect(Object.getOwnPropertyDescriptor(routes, "__proto__")!.value).toEqual({
      limited_rps: 3,
      breaker: "open",
    });
    expect(Object.getOwnPropertyDescriptor(routes, "constructor")!.value).toEqual({
      faults_rps: { drop: 2 },
    });
    // It survives the trip to the browser as JSON.
    expect(Object.keys(JSON.parse(JSON.stringify(routes))).sort()).toEqual([
      "__proto__",
      "constructor",
    ]);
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
