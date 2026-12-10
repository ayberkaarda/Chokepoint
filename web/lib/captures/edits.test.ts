import { describe, expect, it } from "vitest";
import type { CaptureDetail } from "@/lib/api/types";
import { buildEdits, changedLines, editCount, initialState } from "./edits";

const capture: CaptureDetail = {
  id: "18efd6923383dbe1",
  time: "2026-12-10T08:18:19Z",
  route: "/orders",
  method: "POST",
  host: "127.0.0.1:18080",
  path: "/orders",
  status: 200,
  duration_ms: 1.7,
  req_size: 77,
  resp_size: 152,
  req_truncated: false,
  resp_truncated: false,
  req_header: {
    Connection: ["keep-alive"],
    "Content-Length": ["77"],
    "Content-Type": ["application/json"],
    "X-Api-Key": ["[REDACTED]"],
    "X-Forwarded-For": ["1.2.3.4"],
  },
  req_body: '{"customer":"cus_5517","items":[{"sku":"CAT-1182","qty":3}]}',
};

describe("replay edits", () => {
  it("shows only editable headers and marks redacted ones", () => {
    const st = initialState(capture);
    expect(st.headers.map((h) => h.name)).toEqual(["Content-Type", "X-Api-Key"]);
    expect(st.headers[1]).toMatchObject({ redacted: true, value: "" });
    expect(st.body.split("\n")[1]).toBe('  "customer": "cus_5517",');
  });

  it("sends nothing for an untouched request", () => {
    const e = buildEdits(capture, initialState(capture));
    expect(e).toEqual({});
    expect(editCount(e)).toBe(0);
  });

  it("sends changed fields, typed redacted values, removals and JSON bodies", () => {
    const st = initialState(capture);
    st.method = "PUT";
    st.query = "verbose=1";
    st.headers[0]!.removed = true;
    st.headers[1]!.value = "demo-key";
    st.headers.push({ name: "X-Trace", value: "1", redacted: false, removed: false });
    st.body = st.body.replace('"qty": 3', '"qty": 5');
    const e = buildEdits(capture, st);
    expect(e).toEqual({
      method: "PUT",
      query: "verbose=1",
      headers: { set: { "X-Api-Key": "demo-key", "X-Trace": "1" }, remove: ["Content-Type"] },
      body: { customer: "cus_5517", items: [{ sku: "CAT-1182", qty: 5 }] },
    });
    expect(editCount(e)).toBe(6);
  });

  it("sends a non-JSON body as text and requires a body for a truncated capture", () => {
    const st = initialState(capture);
    st.body = "a=1&b=2";
    expect(buildEdits(capture, st).body).toBe("a=1&b=2");
    const cut = { ...capture, req_truncated: true };
    expect(buildEdits(cut, initialState(cut)).body).toBeDefined();
  });

  it("finds changed lines", () => {
    expect([...changedLines("a\nb\nc", "a\nB\nc")]).toEqual([2]);
    expect([...changedLines("a\nb", "a\nb\nc")]).toEqual([3]);
    expect([...changedLines("a\nb", "a\nb")]).toEqual([]);
  });
});
