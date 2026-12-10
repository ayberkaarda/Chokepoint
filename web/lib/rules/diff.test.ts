import { describe, expect, it } from "vitest";
import { contextOf, lineDiff, splitLines, unifiedDiff } from "./diff";

const LIVE = `version: 42
upstreams:
    healthy:
        url: http://upstream-healthy:9001
routes:
    - match:
        path_prefix: /orders
      upstream: healthy
      faults:
        - type: delay
          ms: 300
          probability: 0.1
        - type: status
          code: 503
          probability: 0.02
    - match:
        path_prefix: /payments
      upstream: flaky
      breaker:
        error_rate: 0.5
        min_requests: 20
        open_for: 10s
`;

describe("lineDiff", () => {
  it("returns only equal lines for identical texts", () => {
    const d = lineDiff(["a", "b"], ["a", "b"]);
    expect(d.every((l) => l.op === "equal")).toBe(true);
  });

  it("puts removals before additions in a changed run", () => {
    const d = lineDiff(["a", "b", "c"], ["a", "x", "c"]);
    expect(d.map((l) => `${l.op}:${l.text}`)).toEqual(["equal:a", "remove:b", "add:x", "equal:c"]);
    expect(d[2]!.newLine).toBe(2);
  });
});

describe("unifiedDiff", () => {
  it("names the route and section in each hunk header", () => {
    const draft = LIVE.replace("probability: 0.1", "probability: 0.05")
      .replace("        - type: status\n          code: 503\n          probability: 0.02\n", "")
      .replace("open_for: 10s", "open_for: 20s");
    const d = unifiedDiff(LIVE, draft, 1);
    expect(d.hunks.map((h) => h.header)).toEqual([
      "@@ /orders, faults @@",
      "@@ /payments, breaker @@",
    ]);
    expect(d.added).toBe(2);
    expect(d.removed).toBe(5);
    expect(d.routes).toEqual(["/orders", "/payments"]);
    expect(d.changedLines).toEqual([12, 19]);
  });

  it("is empty for no change", () => {
    expect(unifiedDiff(LIVE, LIVE).hunks).toEqual([]);
  });

  it("labels changes outside routes by their top-level key", () => {
    const d = unifiedDiff(LIVE, LIVE.replace("upstream-healthy:9001", "upstream-healthy:9010"));
    expect(d.hunks[0]!.header).toBe("@@ upstreams @@");
  });

  it("finds routes written in flow style and in JSON", () => {
    const flow = [
      "routes:",
      "  - match: { path_prefix: /orders }",
      "    upstream: a",
      "    faults: []",
    ];
    expect(contextOf(flow, 3)).toMatchObject({ route: "/orders", section: "faults" });
    const json = JSON.stringify(
      { routes: [{ match: { path_prefix: "/x" }, breaker: { open_for: "1s" } }] },
      null,
      2,
    );
    const lines = splitLines(json);
    const at = lines.findIndex((l) => l.includes("open_for"));
    expect(contextOf(lines, at)).toMatchObject({ route: "/x", section: "breaker" });
  });
});
