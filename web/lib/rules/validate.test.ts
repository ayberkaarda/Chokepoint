import { describe, expect, it } from "vitest";
import { convert, locate, parseRules, routeBlocks } from "./document";
import { localCheck, mergeProblems, serverProblems, summarize } from "./validate";

const VALID = `version: 3
upstreams:
  healthy:
    url: http://upstream-healthy:9001
routes:
  - match:
      path_prefix: /orders
      method: [GET, POST]
    upstream: healthy
    rate_limit: { algo: sliding_window, limit: 100, window: 1s, key: header:X-Api-Key }
    faults:
      - { type: delay, ms: 300, probability: 0.1 }
  - match: { path_prefix: /payments }
    upstream: healthy
    breaker: { error_rate: 0.5, min_requests: 20, open_for: 10s }
`;

describe("localCheck", () => {
  it("accepts a valid rule set", () => {
    const r = localCheck(VALID);
    expect(r.problems).toEqual([]);
    expect(summarize(r.parsed.value)).toMatchObject({
      routes: 2,
      upstreams: ["healthy"],
      missingUpstreams: [],
    });
  });

  it("accepts the JSON form, including M7 retry and hedge rules", () => {
    const json = JSON.stringify({
      routes: [
        {
          match: { path_prefix: "/catalog", method: ["GET"] },
          upstream: "tail",
          hedge: { after: "p95", max_extra: 1, budget_ratio: 0.05 },
          retry: { attempts: 2, budget_ratio: 0.1, on: ["connect_error", "503"] },
          timeout: "2s",
        },
      ],
      upstreams: { tail: { url: "http://upstream-tail:9005" } },
    });
    expect(localCheck(json).problems).toEqual([]);
  });

  it("reports a syntax error with its line", () => {
    const r = localCheck("routes:\n  - match: { path_prefix: /a\n    upstream: x\n");
    expect(r.problems.length).toBeGreaterThan(0);
    expect(r.problems[0]!.source).toBe("parse");
    expect(r.problems[0]!.range.startLine).toBeGreaterThanOrEqual(2);
  });

  it("points schema problems at the offending lines", () => {
    const text = VALID.replace("probability: 0.1", "probability: 2").replace(
      "window: 1s",
      "window: soon",
    );
    const r = localCheck(text);
    const byPath = Object.fromEntries(r.problems.map((p) => [p.path, p]));
    expect(byPath["routes[0].faults[0].probability"]?.message).toMatch(/greater than 1/);
    expect(byPath["routes[0].faults[0].probability"]?.range.startLine).toBe(12);
    expect(byPath["routes[0].rate_limit.window"]?.message).toMatch(/duration/);
    expect(byPath["routes[0].rate_limit.window"]?.range.startLine).toBe(10);
  });

  it("names unknown fields and missing required ones", () => {
    const text = VALID.replace(
      "    upstream: healthy\n    breaker",
      "    upstreem: healthy\n    breaker",
    );
    const r = localCheck(text);
    const messages = r.problems.map((p) => p.message);
    expect(messages).toContain("routes[1].upstreem: unknown field upstreem");
    expect(messages).toContain("routes[1]: upstream is required");
    const unknown = r.problems.find((p) => p.message.includes("unknown field"))!;
    expect(unknown.range.startLine).toBe(14);
  });

  it("flags fields a fault type does not take", () => {
    const text = VALID.replace("{ type: delay, ms: 300,", "{ type: delay, ms: 300, code: 503,");
    const r = localCheck(text);
    expect(r.problems.map((p) => p.message)).toContain(
      "routes[0].faults[0].code: code does not apply to delay faults",
    );
  });

  it("refuses a document that is not a mapping", () => {
    expect(localCheck("- a\n- b\n").problems[0]!.message).toMatch(/mapping/);
  });
});

describe("serverProblems", () => {
  const parsed = parseRules(VALID);

  it("maps route details to the field they name", () => {
    const [a, b, c] = serverProblems(parsed, [
      "routes[0]: faults[0].probability must be in [0, 1]",
      'routes[1]: upstream "nope" is not defined in upstreams',
      "routes[1]: same path_prefix and methods as routes[0]",
    ]);
    expect(a!.range.startLine).toBe(12);
    expect(b!.range.startLine).toBe(14);
    // No field named: the route item itself.
    expect(c!.range.startLine).toBe(13);
  });

  it("maps upstream details and decode errors", () => {
    const [u, f, other] = serverProblems(parsed, [
      "upstreams.healthy: needs url or endpoints",
      "decode rules: yaml: unmarshal errors:\n  line 1: field rate_limit not found in type config.Route",
      "…and 3 more problems",
    ]);
    expect(u!.range.startLine).toBe(3);
    expect(f!.message).toBe("unknown field rate_limit");
    expect(f!.range.startLine).toBe(10);
    expect(other!.range.startLine).toBe(1);
  });

  it("does not repeat a problem the schema already reported on the line", () => {
    const local = localCheck(VALID.replace("probability: 0.1", "probability: 2")).problems;
    const server = serverProblems(parsed, ["routes[0]: faults[0].probability must be in [0, 1]"]);
    expect(mergeProblems(local, server)).toHaveLength(local.length);
  });
});

describe("document helpers", () => {
  it("locates nested values and route blocks", () => {
    const p = parseRules(VALID);
    expect(locate(p, ["routes", 1, "breaker", "open_for"]).range.startLine).toBe(15);
    expect(routeBlocks(p).map((b) => [b.label, b.startLine])).toEqual([
      ["/orders", 6],
      ["/payments", 13],
    ]);
  });

  it("converts between YAML and JSON without losing data", () => {
    const p = parseRules(VALID);
    const json = convert(p.value, "json");
    expect(parseRules(json).value).toEqual(p.value);
    expect(parseRules(convert(p.value, "yaml")).value).toEqual(p.value);
  });
});

describe("convert with keys named like Object.prototype members", () => {
  it("keeps __proto__ and constructor keys instead of dropping them", () => {
    const value = JSON.parse(
      '{"version":1,"constructor":1,"upstreams":{"__proto__":{"url":"http://a"}},' +
        '"routes":[{"upstream":"x","__proto__":{"y":1},"toString":2}]}',
    ) as unknown;
    const out = JSON.parse(convert(value, "json")) as Record<string, unknown>;
    expect(Object.keys(out)).toContain("constructor");
    expect(Object.keys(out.upstreams as object)).toEqual(["__proto__"]);
    const route = (out.routes as Record<string, unknown>[])[0]!;
    expect(Object.keys(route).sort()).toEqual(["__proto__", "toString", "upstream"]);
    expect(Object.getOwnPropertyDescriptor(route, "__proto__")!.value).toEqual({ y: 1 });
  });
});

describe("toYaml", () => {
  it("renders leaf mappings in flow style in the documented key order", () => {
    const yaml = convert(
      {
        routes: [
          {
            upstream: "healthy",
            match: { method: ["GET", "POST"], path_prefix: "/orders" },
            rate_limit: { window: "1s", algo: "sliding_window", limit: 100 },
            faults: [{ probability: 0.1, type: "delay", ms: 300 }],
          },
        ],
        version: 3,
      },
      "yaml",
    );
    expect(yaml).toBe(
      [
        "version: 3",
        "routes:",
        "  - match: { path_prefix: /orders, method: [ GET, POST ] }",
        "    upstream: healthy",
        "    rate_limit: { algo: sliding_window, limit: 100, window: 1s }",
        "    faults:",
        "      - { type: delay, ms: 300, probability: 0.1 }",
        "",
      ].join("\n"),
    );
  });
});

describe("serverProblems decode errors", () => {
  it("points a value the engine cannot decode at that value", () => {
    const p = parseRules(VALID.replace("window: 1s", "window: soon"));
    const [x] = serverProblems(p, [
      "decode rules: yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str `soon` into time.Duration",
    ]);
    expect(x!.message).toBe("soon is not a duration such as 250ms or 10s");
    expect(x!.range.startLine).toBe(10);
  });
});
