import { describe, expect, it } from "vitest";
import { config } from "./proxy";

// The matcher source is also a valid regular expression for these paths.
const inner = new RegExp(`^${config.matcher[0]}$`);

describe("proxy matcher (W3, W12)", () => {
  it("covers pages, including paths that merely start with api", () => {
    for (const p of ["/", "/rules", "/captures/18efd5d54b32e87b", "/apix", "/api-docs"]) {
      expect(inner.test(p)).toBe(true);
    }
  });

  it("skips API routes and Next assets", () => {
    for (const p of [
      "/api/admin/rules",
      "/api/live",
      "/api",
      "/_next/static/x.js",
      "/favicon.ico",
    ]) {
      expect(inner.test(p)).toBe(false);
    }
  });

  it("has no clause that lets prefetch requests skip it", () => {
    expect(JSON.stringify(config)).not.toContain("prefetch");
  });
});
