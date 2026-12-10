import { describe, expect, it } from "vitest";
import { filterQuery, matchEndpoint } from "./allowlist";
import { checkJsonContentType, checkSameOrigin, hostAllowed, hostName } from "./guards";

const h = (o: Record<string, string>) => new Headers(o);

describe("allowlist", () => {
  it.each([
    ["GET", "/rules"],
    ["PUT", "/rules"],
    ["POST", "/rules/validate"],
    ["GET", "/rules/schema"],
    ["GET", "/rules/versions/12"],
    ["POST", "/rules/rollback/3"],
    ["GET", "/stats/routes/%2Forders/series"],
    ["GET", "/captures/18efd5d54b32e87b"],
    ["POST", "/captures/18efd5d54b32e87b/replay"],
    ["GET", "/captures/18efd5d54b32e87b/diff/18efd5d54b218377"],
    ["POST", "/loadgen/runs"],
    ["POST", "/loadgen/runs/045b3793f5a3a8d0/stop"],
    ["GET", "/loadgen/runs/045b3793f5a3a8d0/report.html"],
    ["GET", "/loadgen/compare.html"],
  ])("allows %s %s", (m, p) => {
    expect(matchEndpoint(m, p)).toBeDefined();
  });

  it.each([
    ["DELETE", "/rules"],
    ["GET", "/healthz"],
    ["GET", "/ws"],
    ["POST", "/rules"],
    ["GET", "/rules/versions/abc"],
    ["GET", "/captures/../rules"],
    ["GET", "/captures/%2e%2e/rules"],
    ["GET", "/captures/XYZ"],
    ["GET", "//rules"],
    ["PUT", "/loadgen/runs"],
    ["GET", "/metrics"],
  ])("refuses %s %s", (m, p) => {
    expect(matchEndpoint(m, p)).toBeUndefined();
  });

  it("keeps only the endpoint's query parameters", () => {
    const e = matchEndpoint("GET", "/captures")!;
    const q = filterQuery(e, new URLSearchParams("q=status:5xx&limit=10&token=x&before=a"));
    expect(q.toString()).toBe("q=status%3A5xx&limit=10&before=a");
  });
});

describe("host check", () => {
  it("strips ports and brackets", () => {
    expect(hostName("localhost:3000")).toBe("localhost");
    expect(hostName("[::1]:3000")).toBe("[::1]");
    expect(hostName("127.0.0.1")).toBe("127.0.0.1");
  });

  it("allows loopback names and configured patterns only", () => {
    expect(hostAllowed("localhost:3000")).toBe(true);
    expect(hostAllowed("[::1]:3000")).toBe(true);
    expect(hostAllowed("evil.example:3000")).toBe(false);
    expect(hostAllowed(null)).toBe(false);
    const pats = ["localhost", "*.lab.example"];
    expect(hostAllowed("dash.lab.example", pats)).toBe(true);
    expect(hostAllowed("lab.example", pats)).toBe(false);
  });
});

describe("same-origin check", () => {
  it("accepts same-origin fetches", () => {
    expect(checkSameOrigin(h({ "sec-fetch-site": "same-origin", host: "localhost:3000" })).ok).toBe(
      true,
    );
    expect(checkSameOrigin(h({ origin: "http://localhost:3000", host: "localhost:3000" })).ok).toBe(
      true,
    );
  });

  it("refuses cross-site requests and requests without either header", () => {
    expect(checkSameOrigin(h({ "sec-fetch-site": "cross-site", host: "localhost:3000" })).ok).toBe(
      false,
    );
    expect(checkSameOrigin(h({ "sec-fetch-site": "same-site", host: "localhost:3000" })).ok).toBe(
      false,
    );
    expect(checkSameOrigin(h({ origin: "http://evil.example", host: "localhost:3000" })).ok).toBe(
      false,
    );
    expect(checkSameOrigin(h({ origin: "null", host: "localhost:3000" })).ok).toBe(false);
    expect(checkSameOrigin(h({ host: "localhost:3000" })).ok).toBe(false);
  });

  it("refuses a same-origin Sec-Fetch-Site with a foreign Origin", () => {
    const r = checkSameOrigin(
      h({ "sec-fetch-site": "same-origin", origin: "http://evil.example", host: "localhost:3000" }),
    );
    expect(r.ok).toBe(false);
  });

  it("requires a JSON content type", () => {
    expect(checkJsonContentType(h({ "content-type": "application/json; charset=utf-8" })).ok).toBe(
      true,
    );
    expect(checkJsonContentType(h({ "content-type": "text/plain" })).ok).toBe(false);
    expect(
      checkJsonContentType(h({ "content-type": "application/x-www-form-urlencoded" })).ok,
    ).toBe(false);
    expect(checkJsonContentType(h({})).ok).toBe(false);
  });
});
