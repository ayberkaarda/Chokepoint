import { expect, test } from "@playwright/test";

// Smoke spec, not wired into CI yet.
test("shell renders and health endpoint answers", async ({ page, request }) => {
  const health = await request.get("/api/health");
  expect(health.status()).toBe(200);
  expect(await health.json()).toEqual({ status: "ok" });

  await page.goto("/");
  await expect(page.getByRole("banner")).toContainText("Chokepoint");
  await expect(page.getByRole("link", { name: "Traffic" })).toBeVisible();
});
