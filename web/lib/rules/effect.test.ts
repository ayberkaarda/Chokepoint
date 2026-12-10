import { describe, expect, it } from "vitest";
import type { RuleSet } from "@/lib/api/types";
import { expectedEffects, faultRates } from "./effect";

const live: RuleSet = {
  routes: [
    {
      match: { path_prefix: "/orders" },
      upstream: "healthy",
      faults: [
        { type: "delay", ms: 300, probability: 0.1 },
        { type: "status", code: 503, probability: 0.02 },
      ],
    },
    {
      match: { path_prefix: "/payments" },
      upstream: "flaky",
      breaker: { error_rate: 0.5, min_requests: 20, open_for: "10s" },
    },
  ],
};

describe("faultRates", () => {
  it("draws faults in order", () => {
    const r = faultRates(
      [
        { type: "status", code: 503, probability: 0.5 },
        { type: "drop", probability: 0.5 },
      ],
      100,
    );
    expect(r.injected["503"]).toBe(50);
    expect(r.dropped).toBe(25);
  });
});

describe("expectedEffects", () => {
  it("estimates held and injected rates of the draft against live", () => {
    const draft: RuleSet = structuredClone(live);
    draft.routes[0]!.faults = [{ type: "delay", ms: 300, probability: 0.05 }];
    draft.routes[1]!.breaker!.open_for = "20s";
    const effects = expectedEffects(live, draft, { "/orders": 612, "/payments": 184 });
    expect(effects.map((e) => e.route)).toEqual(["/orders", "/payments"]);
    const rows = effects[0]!.rows;
    expect(rows[0]).toMatchObject({ label: "Held 300 ms on /orders", from: "61", to: "31 rps" });
    expect(rows[1]).toMatchObject({ label: "Injected 503 on /orders", from: "12", to: "0 rps" });
    expect(effects[1]!.rows[0]).toMatchObject({
      label: "Breaker on /payments",
      from: "50% for 10s",
      to: "50% for 20s",
    });
  });

  it("lists nothing when the draft equals live", () => {
    expect(expectedEffects(live, structuredClone(live), {})).toEqual([]);
  });
});

describe("expectedEffects key order", () => {
  it("does not count a different key order as a change", () => {
    const reordered = JSON.parse(
      JSON.stringify(live, (_k, v) =>
        v && typeof v === "object" && !Array.isArray(v)
          ? Object.fromEntries(Object.entries(v).reverse())
          : v,
      ),
    ) as RuleSet;
    expect(expectedEffects(live, reordered, {})).toEqual([]);
  });
});
