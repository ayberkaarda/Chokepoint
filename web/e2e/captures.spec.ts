import { expect, test } from "@playwright/test";

test("filter captures, inspect one, edit and replay it, and see the diff", async ({ page }) => {
  await page.goto("/captures");
  const filter = page.getByLabel("Filter", { exact: true });
  await filter.fill("route:/orders method:POST status:200");
  await page.getByRole("button", { name: "Apply" }).click();
  await expect(page).toHaveURL(/q=route%3A%2Forders/);

  const table = page.getByRole("table", { name: "Captured exchanges, newest first" });
  const firstRow = table.locator("tbody tr").first();
  await expect(firstRow).toContainText("POST");
  await expect(firstRow).toContainText("/orders");
  await firstRow.click();
  await expect(page).toHaveURL(/id=[0-9a-f]{16}/);

  // Keyboard moves the selection.
  await firstRow.focus();
  await page.keyboard.press("ArrowDown");
  await expect(table.locator('tbody tr[aria-selected="true"]')).toHaveCount(1);

  await page.getByRole("link", { name: "Edit and replay" }).click();
  await expect(page).toHaveURL(/\/captures\/[0-9a-f]{16}$/);
  const editor = page
    .getByRole("complementary", { name: "Edit and replay" })
    .or(page.getByRole("region", { name: "Edit and replay" }));
  const body = page.locator("#replay-body");
  const text = await body.inputValue();
  expect(text).toContain("qty");
  await body.fill(text.replace(/"qty":\s*\d+/, '"qty": 42'));
  await expect(editor.first().getByText(/line.* edited/)).toBeVisible();
  await page.getByRole("button", { name: "Replay request" }).click();

  await expect(page.getByRole("heading", { name: "Response diff" })).toBeVisible({
    timeout: 20_000,
  });
  await expect(page.getByRole("region", { name: /^Replay.* response body$/ })).toContainText("42");
});

test("a malformed filter is reported inline and cannot be applied", async ({ page }) => {
  await page.goto("/captures");
  const filter = page.getByLabel("Filter", { exact: true });
  await filter.fill("status:>>abc");
  await expect(filter).toHaveAttribute("aria-invalid", "true");
  await expect(page.locator("#capture-filter-problems")).toBeVisible();
  await expect(page.getByRole("button", { name: "Apply" })).toBeDisabled();
});

test("copies a capture as curl for bash and for PowerShell", async ({ page, context }) => {
  await context.grantPermissions(["clipboard-read", "clipboard-write"]);
  await page.goto("/captures");
  const table = page.getByRole("table", { name: "Captured exchanges, newest first" });
  await table.locator("tbody tr").first().click();
  await expect(page).toHaveURL(/id=[0-9a-f]{16}/);

  await page.getByRole("button", { name: "Copy as curl (bash)" }).click();
  await expect(page.getByRole("status").filter({ hasText: "Copied for bash" })).toBeVisible();
  const bash = await page.evaluate(() => navigator.clipboard.readText());
  expect(bash.split("\n")[0]).toContain("POSIX shell");
  expect(bash).toMatch(/^curl --globoff /m);
  expect(bash).not.toContain("--data-binary '");

  await page.getByRole("button", { name: "Copy as curl (PowerShell)" }).click();
  await expect(page.getByRole("status").filter({ hasText: "Copied for PowerShell" })).toBeVisible();
  const ps = await page.evaluate(() => navigator.clipboard.readText());
  expect(ps.split("\n")[0]).toContain("PowerShell");
  expect(ps).toContain("'@ | curl.exe --config -");
  expect(ps).toMatch(/^globoff$/m);
});

test("the relay refuses reads from other sites", async ({ request }) => {
  const cross = await request.get("/api/admin/captures?q=status:5xx", {
    headers: { "Sec-Fetch-Site": "cross-site" },
  });
  expect(cross.status()).toBe(403);
  const own = await request.get("/api/admin/captures?q=status:5xx", {
    headers: { "Sec-Fetch-Site": "same-origin" },
  });
  expect(own.status()).toBe(200);
  const live = await request.get("/api/live", {
    headers: { "Sec-Fetch-Site": "cross-site" },
  });
  expect(live.status()).toBe(403);
});
