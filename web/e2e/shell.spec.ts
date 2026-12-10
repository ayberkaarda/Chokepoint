import { expect, test } from "@playwright/test";

test("health answers and pages carry a nonce CSP and framing protection", async ({ request }) => {
  const health = await request.get("/api/health");
  expect(health.status()).toBe(200);
  const page = await request.get("/");
  const csp = page.headers()["content-security-policy"] ?? "";
  expect(csp).toMatch(/script-src 'self' 'nonce-[^']+' 'strict-dynamic'/);
  expect(csp).toContain("frame-ancestors 'none'");
  expect(csp).not.toContain("unsafe-eval");
  expect(page.headers()["x-frame-options"]).toBe("DENY");
});

test("the admin relay refuses cross-site writes and endpoints outside its list", async ({
  request,
}) => {
  const put = await request.put("/api/admin/rules", {
    headers: { Origin: "http://evil.example", "Content-Type": "application/json" },
    data: {},
  });
  expect(put.status()).toBe(403);
  const form = await request.post("/api/admin/loadgen/runs", {
    headers: { "Sec-Fetch-Site": "same-origin", "Content-Type": "text/plain" },
    data: "{}",
  });
  expect(form.status()).toBe(415);
  expect((await request.get("/api/admin/healthz")).status()).toBe(404);
  const rules = await request.get("/api/admin/rules");
  expect(rules.status()).toBe(200);
  expect(await rules.json()).toHaveProperty("rules.routes");
});

test("the live stream relays stats frames over SSE", async ({ page }) => {
  await page.goto("/");
  const frame = await page.evaluate(
    () =>
      new Promise<string>((resolve, reject) => {
        const es = new EventSource("/api/live");
        const t = setTimeout(() => reject(new Error("no frame")), 10_000);
        es.onmessage = (ev) => {
          clearTimeout(t);
          es.close();
          resolve(ev.data as string);
        };
      }),
  );
  const parsed = JSON.parse(frame) as { type: string; routes: unknown[]; policy: unknown };
  expect(parsed.type).toBe("stats");
  expect(parsed.routes.length).toBeGreaterThan(0);
  expect(parsed).toHaveProperty("policy");
});

test("tabs navigate between the screens", async ({ page }) => {
  await page.goto("/");
  await expect(page.getByRole("heading", { level: 1, name: "Traffic flow" })).toBeVisible();
  await expect(page.getByRole("status").filter({ hasText: "live, 1 s snapshots" })).toBeVisible();
  for (const [tab, path] of [
    ["Routes", "/routes"],
    ["Rules", "/rules"],
    ["Captures", "/captures"],
    ["Load runs", "/load"],
    ["Flow", "/"],
  ] as const) {
    await page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: tab }).click();
    await expect(page).toHaveURL(new RegExp(`${path === "/" ? "/$" : path}`));
    await expect(
      page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: tab }),
    ).toHaveAttribute("aria-current", "page");
  }
});
