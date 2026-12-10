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
