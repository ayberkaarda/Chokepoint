import { expect, test } from "@playwright/test";

test("the flow canvas draws live routes and the inspector follows the selection", async ({
  page,
}) => {
  await page.goto("/");
  const canvas = page.getByRole("region", { name: "Flow canvas" });
  await expect(canvas.getByRole("button", { name: /^Route \/orders,/ })).toBeVisible();
  await expect(canvas.getByRole("button", { name: /^Route \/payments,/ })).toBeVisible();

  await canvas.getByRole("button", { name: /^Rate limiter:/ }).click();
  const inspector = page.getByRole("complementary", { name: "Stage inspector" });
  await expect(inspector.getByRole("heading", { name: "Rate limiter" })).toBeVisible();

  // Keyboard: focus the breaker station and select it.
  await canvas.getByRole("button", { name: /^Circuit breaker:/ }).focus();
  await page.keyboard.press("Enter");
  await expect(inspector.getByRole("heading", { name: "Circuit breaker" })).toBeVisible();

  await canvas.getByRole("button", { name: /^Route \/orders,/ }).click();
  await canvas.getByRole("button", { name: /^Fault injector:/ }).click();
  await expect(inspector.getByText("/orders").first()).toBeVisible();
  await expect(inspector.getByRole("link", { name: /Edit rule v\d+/ })).toBeVisible();
});

test("the timeline scrubber replays an earlier second and returns to live", async ({ page }) => {
  await page.goto("/");
  const slider = page.getByRole("slider", { name: "Moment drawn by the flow canvas" });
  await expect(slider).toBeVisible();
  await slider.focus();
  for (let i = 0; i < 5; i++) await page.keyboard.press("ArrowLeft");
  const banner = page.getByRole("status").filter({ hasText: "Showing" });
  await expect(banner).toBeVisible();
  await banner.getByRole("button", { name: "Back to live" }).click();
  await expect(banner).toHaveCount(0);
});

test("route detail shows the histogram, percentiles and settings", async ({ page }) => {
  await page.goto("/routes");
  await page.getByRole("link", { name: "/orders", exact: true }).click();
  await expect(page.getByRole("heading", { level: 1, name: "/orders" })).toBeVisible();
  await expect(page.getByRole("img", { name: /Latency histogram of \/orders/ })).toBeVisible();
  await expect(page.getByRole("heading", { name: /p50, p95 and p99/ })).toBeVisible();
  const settings = page.getByRole("complementary", { name: "Route settings" });
  await expect(settings.getByText("Rate limit")).toBeVisible();
  await expect(settings.getByRole("link", { name: "Edit in rules" })).toBeVisible();
});
