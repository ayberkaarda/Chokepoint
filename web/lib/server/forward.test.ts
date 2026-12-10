import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { forwardAdmin } from "./forward";

const calls: { url: string; init: RequestInit }[] = [];

beforeEach(() => {
  calls.length = 0;
  process.env.CHOKEPOINT_ADMIN_URL = "http://admin.test:8081";
  process.env.CHOKEPOINT_ADMIN_TOKEN = "s3cret";
  process.env.HOSTNAME = "127.0.0.1";
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init: RequestInit) => {
      calls.push({ url, init });
      return new Response('{"ok":true}', {
        status: 200,
        headers: {
          "Content-Type": "application/json",
          ETag: '"4"',
          "Set-Cookie": "x=1",
          Server: "go",
        },
      });
    }),
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  delete process.env.CHOKEPOINT_ADMIN_TOKEN;
  delete process.env.CHOKEPOINT_WEB_HOSTS;
  delete process.env.CHOKEPOINT_WEB_ORIGINS;
  delete process.env.CHOKEPOINT_WEB_IN_CONTAINER;
  delete process.env.HOSTNAME;
});

const req = (method: string, url: string, headers: Record<string, string> = {}, body?: string) =>
  new Request(url, { method, headers: { host: "localhost:3000", ...headers }, body });

describe("forwardAdmin", () => {
  it("adds the token server-side and passes allowed query parameters only", async () => {
    const res = await forwardAdmin(
      req("GET", "http://localhost:3000/api/admin/captures?q=status:5xx&evil=1"),
      ["captures"],
    );
    expect(res.status).toBe(200);
    expect(calls[0]!.url).toBe("http://admin.test:8081/captures?q=status%3A5xx");
    expect(new Headers(calls[0]!.init.headers).get("authorization")).toBe("Bearer s3cret");
    expect(res.headers.get("etag")).toBe('"4"');
    expect(res.headers.get("set-cookie")).toBeNull();
    expect(res.headers.get("server")).toBeNull();
  });

  it("never forwards the browser's own Authorization or cookies", async () => {
    await forwardAdmin(
      req("GET", "http://localhost:3000/api/admin/rules", {
        authorization: "Bearer mine",
        cookie: "a=b",
      }),
      ["rules"],
    );
    const sent = new Headers(calls[0]!.init.headers);
    expect(sent.get("authorization")).toBe("Bearer s3cret");
    expect(sent.get("cookie")).toBeNull();
  });

  it("re-encodes a route label segment", async () => {
    await forwardAdmin(req("GET", "http://localhost:3000/api/admin/stats/routes/x/series"), [
      "stats",
      "routes",
      "/orders",
      "series",
    ]);
    expect(calls[0]!.url).toBe("http://admin.test:8081/stats/routes/%2Forders/series");
  });

  it("refuses endpoints outside the allowlist", async () => {
    const res = await forwardAdmin(req("GET", "http://localhost:3000/api/admin/ws"), ["ws"]);
    expect(res.status).toBe(404);
    expect(calls).toHaveLength(0);
  });

  it("refuses a mutating request from another site", async () => {
    const res = await forwardAdmin(
      req(
        "PUT",
        "http://localhost:3000/api/admin/rules",
        { origin: "http://evil.example", "content-type": "application/json" },
        "{}",
      ),
      ["rules"],
    );
    expect(res.status).toBe(403);
    expect(calls).toHaveLength(0);
  });

  it("refuses a mutating request that is not JSON", async () => {
    const res = await forwardAdmin(
      req(
        "POST",
        "http://localhost:3000/api/admin/loadgen/runs",
        { "sec-fetch-site": "same-origin", "content-type": "text/plain" },
        "{}",
      ),
      ["loadgen", "runs"],
    );
    expect(res.status).toBe(415);
  });

  it("forwards a same-origin JSON write with If-Match", async () => {
    const res = await forwardAdmin(
      req(
        "PUT",
        "http://localhost:3000/api/admin/rules",
        {
          "sec-fetch-site": "same-origin",
          "content-type": "application/json",
          "if-match": '"3"',
          "x-other": "nope",
        },
        '{"routes":[]}',
      ),
      ["rules"],
    );
    expect(res.status).toBe(200);
    const sent = new Headers(calls[0]!.init.headers);
    expect(sent.get("if-match")).toBe('"3"');
    expect(sent.get("x-other")).toBeNull();
    expect(calls[0]!.init.body).toBe('{"routes":[]}');
  });

  it("does not forward a body to endpoints that take none", async () => {
    await forwardAdmin(
      req(
        "POST",
        "http://localhost:3000/api/admin/loadgen/runs/045b3793f5a3a8d0/stop",
        { "sec-fetch-site": "same-origin", "content-type": "application/json" },
        '{"x":1}',
      ),
      ["loadgen", "runs", "045b3793f5a3a8d0", "stop"],
    );
    expect(calls[0]!.init.body).toBeUndefined();
  });

  it("refuses unknown hosts (DNS rebinding)", async () => {
    const r = new Request("http://evil.example/api/admin/rules", {
      headers: { host: "evil.example" },
    });
    expect((await forwardAdmin(r, ["rules"])).status).toBe(403);
  });

  it("refuses an over-long query parameter instead of dropping it (W4)", async () => {
    const res = await forwardAdmin(
      req("GET", `http://localhost:3000/api/admin/captures?q=${"a".repeat(3000)}&limit=5`),
      ["captures"],
    );
    expect(res.status).toBe(414);
    expect(((await res.json()) as { error: string }).error).toContain("q");
    expect(calls).toHaveLength(0);
  });

  it("passes an encoded note of the full 200 bytes of text", async () => {
    const note = "UTF-8''" + "%C4%B1".repeat(100);
    const res = await forwardAdmin(
      req(
        "PUT",
        "http://localhost:3000/api/admin/rules",
        {
          "sec-fetch-site": "same-origin",
          "content-type": "application/json",
          "if-match": '"3"',
          "x-chokepoint-note": note,
        },
        "{}",
      ),
      ["rules"],
    );
    expect(res.status).toBe(200);
    expect(new Headers(calls[0]!.init.headers).get("x-chokepoint-note")).toBe(note);
  });

  it("refuses an over-long allowed header instead of dropping it (W4)", async () => {
    const res = await forwardAdmin(
      req(
        "PUT",
        "http://localhost:3000/api/admin/rules",
        {
          "sec-fetch-site": "same-origin",
          "content-type": "application/json",
          "if-match": '"3"',
          "x-chokepoint-note": "n".repeat(700),
        },
        "{}",
      ),
      ["rules"],
    );
    expect(res.status).toBe(431);
    expect(calls).toHaveLength(0);
  });

  it("stops reading a chunked body past the cap (W5)", async () => {
    let pulled = 0;
    const chunk = new Uint8Array(64 * 1024).fill(32);
    const body = new ReadableStream<Uint8Array>({
      pull(c) {
        pulled++;
        if (pulled > 1000) c.close();
        else c.enqueue(chunk);
      },
    });
    const r = new Request("http://localhost:3000/api/admin/rules", {
      method: "PUT",
      headers: {
        host: "localhost:3000",
        "sec-fetch-site": "same-origin",
        "content-type": "application/json",
        "if-match": '"1"',
      },
      body,
      duplex: "half",
    } as RequestInit);
    const res = await forwardAdmin(r, ["rules"]);
    expect(res.status).toBe(413);
    // 1 MiB is 16 chunks of 64 KiB: reading stopped right after the cap.
    expect(pulled).toBeLessThan(25);
    expect(calls).toHaveLength(0);
  });
});

describe("relay reads from other sites", () => {
  const get = (headers: Record<string, string>) =>
    forwardAdmin(req("GET", 'http://localhost:3000/api/admin/captures?q=text:"secret"', headers), [
      "captures",
    ]);

  it("refuses a cross-site or same-site read, so another page cannot time /captures?q=", async () => {
    for (const site of ["cross-site", "same-site"]) {
      const res = await get({ "sec-fetch-site": site });
      expect(res.status).toBe(403);
    }
    expect(calls).toHaveLength(0);
  });

  it("serves the dashboard's own reads and a typed-in address", async () => {
    expect((await get({ "sec-fetch-site": "same-origin" })).status).toBe(200);
    expect((await get({ "sec-fetch-site": "none" })).status).toBe(200);
    expect(calls).toHaveLength(2);
  });

  it("serves a client without Sec-Fetch-Site only on a loopback Host", async () => {
    process.env.CHOKEPOINT_WEB_HOSTS = "dash.example.com";
    expect((await get({})).status).toBe(200);
    const remote = new Request("http://dash.example.com/api/admin/captures", {
      headers: { host: "dash.example.com" },
    });
    const res = await forwardAdmin(remote, ["captures"]);
    expect(res.status).toBe(403);
    expect(calls).toHaveLength(1);
  });
});

describe("admin token on a dashboard reachable from the network", () => {
  const get = () => forwardAdmin(req("GET", "http://localhost:3000/api/admin/rules"), ["rules"]);
  const sentAuth = () => new Headers(calls.at(-1)!.init.headers).get("authorization");

  it("is not attached when bound beyond loopback with no host names configured, and says why", async () => {
    const log = vi.spyOn(console, "error").mockImplementation(() => undefined);
    for (const bind of ["0.0.0.0", "::", "192.168.1.20", "dash"]) {
      process.env.HOSTNAME = bind;
      await get();
      expect(sentAuth(), bind).toBeNull();
    }
    delete process.env.HOSTNAME; // the standalone server's default is 0.0.0.0
    await get();
    expect(sentAuth()).toBeNull();
    expect(log).toHaveBeenCalled();
    expect(String(log.mock.calls[0]![0])).toMatch(/CHOKEPOINT_ADMIN_TOKEN.*CHOKEPOINT_WEB_HOSTS/s);
  });

  it("is attached on loopback, with host names or origins configured, or in the image", async () => {
    for (const bind of ["127.0.0.1", "localhost", "::1", "[::1]", "127.0.0.2"]) {
      process.env.HOSTNAME = bind;
      await get();
      expect(sentAuth(), bind).toBe("Bearer s3cret");
    }
    process.env.HOSTNAME = "0.0.0.0";
    process.env.CHOKEPOINT_WEB_HOSTS = "dash.example.com";
    await get();
    expect(sentAuth()).toBe("Bearer s3cret");
    delete process.env.CHOKEPOINT_WEB_HOSTS;
    process.env.CHOKEPOINT_WEB_ORIGINS = "https://dash.example.com";
    await get();
    expect(sentAuth()).toBe("Bearer s3cret");
    delete process.env.CHOKEPOINT_WEB_ORIGINS;
    process.env.CHOKEPOINT_WEB_IN_CONTAINER = "1";
    await get();
    expect(sentAuth()).toBe("Bearer s3cret");
  });

  it("does not count refused host patterns as configured", async () => {
    vi.spyOn(console, "warn").mockImplementation(() => undefined);
    vi.spyOn(console, "error").mockImplementation(() => undefined);
    process.env.HOSTNAME = "0.0.0.0";
    process.env.CHOKEPOINT_WEB_HOSTS = "*";
    await get();
    expect(sentAuth()).toBeNull();
  });
});
