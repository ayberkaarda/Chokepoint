import { describe, expect, it } from "vitest";
import { filterQuery, matchEndpoint } from "./allowlist";
import {
  allowedHosts,
  allowedOrigins,
  checkJsonContentType,
  checkReadSite,
  checkSameOrigin,
  exposureProblem,
  hostAllowed,
  hostName,
} from "./guards";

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
    const { query: q } = filterQuery(
      e,
      new URLSearchParams("q=status:5xx&limit=10&token=x&before=a"),
    );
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

describe("host patterns (R1, R2)", () => {
  it("refuses wildcards over common multi-part public suffixes", () => {
    const list = allowedHosts("*.co.uk, *.com.tr, *.lab.example.co.uk, *.example.com");
    expect(list).not.toContain("*.co.uk");
    expect(list).not.toContain("*.com.tr");
    expect(hostAllowed("evil.co.uk", list)).toBe(false);
    expect(hostAllowed("dash.lab.example.co.uk", list)).toBe(true);
    expect(hostAllowed("dash.example.com", list)).toBe(true);
  });

  it("strips a port from a pattern so it still matches", () => {
    const list = allowedHosts("dash.example.com:3000, [::2]:3000");
    expect(list).toContain("dash.example.com");
    expect(list).toContain("[::2]");
    expect(hostAllowed("dash.example.com:3000", list)).toBe(true);
    expect(hostAllowed("dash.example.com:8443", list)).toBe(true);
  });
});

describe("host and origin configuration (W6, W7)", () => {
  it("refuses * and single-label wildcards in CHOKEPOINT_WEB_HOSTS", () => {
    const list = allowedHosts("*, *.com, dash.example.com, *.lab.example");
    expect(list).not.toContain("*");
    expect(list).not.toContain("*.com");
    expect(list).toContain("dash.example.com");
    expect(list).toContain("*.lab.example");
    expect(hostAllowed("evil.example", list)).toBe(false);
  });

  it("accepts a configured public origin when a reverse proxy rewrote Host", () => {
    const origins = allowedOrigins("https://dash.example.com, nonsense, ftp://x");
    expect(origins).toEqual(["https://dash.example.com"]);
    const headers = h({
      "sec-fetch-site": "same-origin",
      origin: "https://dash.example.com",
      host: "web:3000",
    });
    expect(checkSameOrigin(headers, origins, ["web"]).ok).toBe(true);
    expect(checkSameOrigin(headers, [], ["web"]).ok).toBe(false);
  });

  it("still refuses a same-host Origin whose host is not allowed (DNS rebinding)", () => {
    const headers = h({ origin: "http://rebound.example:3000", host: "rebound.example:3000" });
    expect(checkSameOrigin(headers, [], allowedHosts("")).ok).toBe(false);
  });

  it("refuses another port on the same host", () => {
    const headers = h({ origin: "http://localhost:5173", host: "localhost:3000" });
    expect(checkSameOrigin(headers, [], allowedHosts("")).ok).toBe(false);
  });
});

describe("read check", () => {
  it("accepts same-origin and typed-in reads, refuses other sites", () => {
    expect(checkReadSite(h({ "sec-fetch-site": "same-origin", host: "dash.example" })).ok).toBe(
      true,
    );
    expect(checkReadSite(h({ "sec-fetch-site": "none", host: "dash.example" })).ok).toBe(true);
    expect(checkReadSite(h({ "sec-fetch-site": "cross-site", host: "localhost:3000" })).ok).toBe(
      false,
    );
    expect(checkReadSite(h({ "sec-fetch-site": "same-site", host: "localhost:3000" })).ok).toBe(
      false,
    );
  });

  it("accepts a client without Sec-Fetch-Site on a loopback Host only", () => {
    for (const host of ["localhost:3000", "127.0.0.1", "[::1]:3000"]) {
      expect(checkReadSite(h({ host })).ok, host).toBe(true);
    }
    expect(checkReadSite(h({ host: "dash.example" })).ok).toBe(false);
    expect(checkReadSite(h({})).ok).toBe(false);
  });
});

describe("exposure check", () => {
  it("names the problem when bound beyond loopback with nothing configured", () => {
    expect(exposureProblem({ HOSTNAME: "0.0.0.0" })).toMatch(/0\.0\.0\.0/);
    expect(exposureProblem({})).toMatch(/0\.0\.0\.0/);
    expect(exposureProblem({ HOSTNAME: "0.0.0.0", CHOKEPOINT_WEB_HOSTS: "*" })).toBeDefined();
    expect(exposureProblem({ HOSTNAME: "127.0.0.1" })).toBeUndefined();
    expect(
      exposureProblem({ HOSTNAME: "0.0.0.0", CHOKEPOINT_WEB_HOSTS: "dash.lab" }),
    ).toBeUndefined();
    expect(
      exposureProblem({ HOSTNAME: "::", CHOKEPOINT_WEB_ORIGINS: "https://dash.lab" }),
    ).toBeUndefined();
    expect(
      exposureProblem({ HOSTNAME: "0.0.0.0", CHOKEPOINT_WEB_IN_CONTAINER: "1" }),
    ).toBeUndefined();
  });
});
