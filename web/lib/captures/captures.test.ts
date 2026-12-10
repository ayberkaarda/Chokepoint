import { describe, expect, it } from "vitest";
import type { CaptureDetail, CaptureSummary } from "@/lib/api/types";
import { toCurl } from "./curl";
import { addTerm, filterProblems, parseTerms, removeTerm, tokenize } from "./filter";
import { alignLines, changeCounts, markLines, prettyLines } from "./jsonlines";
import { captureTag, facets, mergeCaptures, newIds, statusText } from "./stream";

describe("filter tokenizer", () => {
  it("splits fields, operators, values, negation and quotes", () => {
    const q = 'route:/orders -status:2xx latency:>=300ms "order 42" timeout';
    const kinds = tokenize(q).map((t) => [t.kind, t.text]);
    expect(kinds).toEqual([
      ["field", "route"],
      ["colon", ":"],
      ["value", "/orders"],
      ["space", " "],
      ["neg", "-"],
      ["field", "status"],
      ["colon", ":"],
      ["value", "2xx"],
      ["space", " "],
      ["field", "latency"],
      ["colon", ":"],
      ["op", ">="],
      ["value", "300ms"],
      ["space", " "],
      ["quoted", '"order 42"'],
      ["space", " "],
      ["text", "timeout"],
    ]);
    expect(
      tokenize(q)
        .map((t) => t.text)
        .join(""),
    ).toBe(q);
    expect(filterProblems(q)).toEqual([]);
  });

  it("keeps escaped quotes inside a quoted term", () => {
    const terms = parseTerms('"say \\"hi\\"" method:GET,POST');
    expect(terms).toHaveLength(2);
    expect(terms[1]).toMatchObject({ field: "method", value: "GET,POST" });
  });

  it("flags malformed terms", () => {
    expect(filterProblems("status:>")).toHaveLength(1);
    expect(filterProblems("status:abc")[0]).toContain("status");
    expect(filterProblems("latency:300")[0]).toContain("comparison");
    expect(filterProblems("foo:bar")[0]).toContain("unknown field");
    expect(filterProblems('"open quote')[0]).toContain("unclosed");
    expect(filterProblems("route:")[0]).toContain("missing");
    expect(filterProblems("route:>3")[0]).toContain("comparisons");
    expect(filterProblems("status:>=400 status:503 status:5xx latency:>1s")).toEqual([]);
    expect(tokenize("foo:bar").every((t) => t.error)).toBe(true);
  });

  it("adds and removes terms without duplicates", () => {
    expect(addTerm("route:/orders", "status:5xx")).toBe("route:/orders status:5xx");
    expect(addTerm("route:/orders  status:5xx", "status:5xx")).toBe("route:/orders  status:5xx");
    expect(addTerm("", "status:444")).toBe("status:444");
    expect(removeTerm("a status:5xx b", "status:5xx")).toBe("a b");
  });
});

describe("curl", () => {
  const c: CaptureDetail = {
    id: "18a2b3c4d5e6f708",
    time: "2026-12-10T10:15:02Z",
    route: "/orders",
    method: "POST",
    host: "localhost:8080",
    path: "/orders",
    query: "verbose=1",
    status: 200,
    duration_ms: 1,
    req_size: 10,
    resp_size: 10,
    req_truncated: false,
    resp_truncated: false,
    req_header: {
      Authorization: ["[REDACTED]"],
      "Content-Type": ["application/json"],
      "Content-Length": ["28"],
      "X-Note": ["it's"],
    },
    req_body: '{"item":"widget"}',
  };

  it("builds a command without redacted or framing headers", () => {
    const out = toCurl(c);
    expect(out).toContain("# redacted at capture, supply your own: Authorization");
    expect(out).toContain("curl --globoff -X 'POST' 'http://localhost:8080/orders?verbose=1'");
    expect(out).toContain("# captured Host: localhost:8080");
    expect(out).toContain("-H 'Content-Type: application/json'");
    expect(out).toContain(`-H 'X-Note: it'\\''s'`);
    expect(out).not.toContain("Content-Length");
    expect(out).not.toContain("[REDACTED]");
    expect(out).toContain(`--data-raw '{"item":"widget"}'`);
  });
});

describe("json lines", () => {
  const from = { order_id: "a", items: [{ sku: "X", qty: 2 }], total: 10 };
  const to = { order_id: "a", items: [{ sku: "X", qty: 3 }], total: 15, warnings: ["low"] };
  const changes = [
    { op: "change" as const, path: "/items/0/qty", from: 2, to: 3 },
    { op: "change" as const, path: "/total", from: 10, to: 15 },
    { op: "add" as const, path: "/warnings", to: ["low"] },
  ];

  it("pretty-prints with a pointer per line", () => {
    const lines = prettyLines(from);
    expect(lines.map((l) => l.text)).toEqual([
      "{",
      '  "order_id": "a",',
      '  "items": [',
      "    {",
      '      "sku": "X",',
      '      "qty": 2',
      "    }",
      "  ],",
      '  "total": 10',
      "}",
    ]);
    expect(lines[5]!.path).toBe("/items/0/qty");
    expect(prettyLines({ "a/b": 1 })[1]!.path).toBe("/a~1b");
  });

  it("marks changed lines and aligns added ones against a gap", () => {
    const left = markLines(prettyLines(from), changes, "from");
    const right = markLines(prettyLines(to), changes, "to");
    expect(left.filter((l) => l.tone).map((l) => l.path)).toEqual(["/items/0/qty", "/total"]);
    expect(right.filter((l) => l.tone).map((l) => l.path)).toEqual([
      "/items/0/qty",
      "/total",
      "/warnings",
      "/warnings/0",
      "/warnings",
    ]);
    const rows = alignLines(left, right);
    const gaps = rows.filter((r) => !r.left).map((r) => r.right!.path);
    expect(gaps).toEqual(["/warnings", "/warnings/0", "/warnings"]);
    expect(rows.every((r) => !r.left || !r.right || r.left.path === r.right.path)).toBe(true);
    expect(changeCounts(changes)).toEqual({ change: 2, add: 1, remove: 0 });
  });
});

describe("capture stream", () => {
  const s = (id: string, extra: Partial<CaptureSummary> = {}): CaptureSummary => ({
    id,
    time: "2026-12-10T10:15:02Z",
    route: "/orders",
    method: "GET",
    host: "h",
    path: "/orders",
    status: 200,
    duration_ms: 1,
    req_size: 0,
    resp_size: 0,
    req_truncated: false,
    resp_truncated: false,
    ...extra,
  });

  it("merges pages newest first without duplicates and finds new rows", () => {
    const a = [s("00000000000000a3"), s("00000000000000a1")];
    const b = [s("00000000000000a4"), s("00000000000000a3")];
    const merged = mergeCaptures(a, b);
    expect(merged.map((c) => c.id)).toEqual([
      "00000000000000a4",
      "00000000000000a3",
      "00000000000000a1",
    ]);
    expect([...newIds(a, merged)]).toEqual(["00000000000000a4"]);
    expect(mergeCaptures(a, b, 2)).toHaveLength(2);
  });

  it("tags and counts", () => {
    expect(captureTag(s("1", { status: 444 }))).toMatchObject({ label: "dropped", bolt: true });
    expect(captureTag(s("1", { status: 502, error: "upstream timeout" }))).toMatchObject({
      tone: "failed",
    });
    expect(captureTag(s("1", { replay_of: "x" }))?.label).toBe("replay");
    expect(captureTag(s("1", { attempts: 2 }))?.label).toBe("2 attempts");
    expect(captureTag(s("1"))).toBeUndefined();
    const f = facets([
      s("1", { status: 503 }),
      s("2", { duration_ms: 400 }),
      s("3", { status: 444 }),
    ]);
    expect(f).toMatchObject({ matched: 3, failed: 1, slow: 1, dropped: 1 });
    expect(statusText(201)).toBe("201 Created");
    expect(statusText(299)).toBe("299");
  });
});
