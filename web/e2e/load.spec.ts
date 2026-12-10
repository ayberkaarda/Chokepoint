import { expect, test } from "@playwright/test";

test("a load run starts, shows live progress and stops", async ({ page }) => {
  await page.goto("/load");
  // With no runs kept the form is already open; otherwise open it.
  const form = page.getByRole("form", { name: "New load run" });
  const newRun = page.getByRole("button", { name: "New run" }).first();
  await expect(form.or(newRun).first()).toBeVisible();
  if (!(await form.isVisible())) await newRun.click();
  await page
    .getByRole("group", { name: "Presets" })
    .getByRole("button", { name: "Short ramp, 20 s" })
    .click();
  await page.getByRole("button", { name: "Start run" }).click();

  const stop = page.getByRole("button", { name: "Stop run" });
  await expect(stop).toBeVisible();
  await expect(page).toHaveURL(/\/load\?run=[0-9a-f]{16}/);
  // A few seconds of live series, then stop.
  await page.waitForTimeout(6000);
  await expect(page.getByText(/running/i).first()).toBeVisible();
  await stop.click();
  await expect(page.getByRole("button", { name: "Run again" })).toBeVisible({ timeout: 20_000 });
  await expect(page.getByText(/stopped/i).first()).toBeVisible();
  await expect(page.getByRole("slider", { name: "Moment of the run" })).toBeVisible();
  await expect(page.getByRole("link", { name: "Export report" })).toHaveAttribute(
    "href",
    /\/api\/admin\/loadgen\/runs\/[0-9a-f]{16}\/report\.html\?download=1/,
  );
});

test("the HTML report is served through the relay with its own strict CSP", async ({ request }) => {
  const runs = (await (await request.get("/api/admin/loadgen/runs")).json()) as {
    runs: { id: string }[];
  };
  test.skip(runs.runs.length === 0, "no run kept");
  const res = await request.get(`/api/admin/loadgen/runs/${runs.runs[0]!.id}/report.html`);
  expect(res.status()).toBe(200);
  expect(res.headers()["content-type"]).toContain("text/html");
  expect(res.headers()["content-security-policy"]).toContain("default-src 'none'");
});
