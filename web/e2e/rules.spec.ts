import { expect, test, type Page } from "@playwright/test";

/** Puts the caret at the end of the first editor line containing `text`. */
async function caretAfter(page: Page, text: string) {
  const line = page.locator(".monaco-editor .view-line", { hasText: text }).first();
  await line.click();
  await page.keyboard.press("End");
}

test("a typo is caught by the schema before anything is sent", async ({ page }) => {
  await page.goto("/rules?route=%2Forders");
  await expect(page.locator(".monaco-editor")).toBeVisible();
  await caretAfter(page, "upstream: healthy");
  await page.keyboard.press("Enter");
  await page.keyboard.insertText("rate_limt: { algo: token_bucket }");
  await expect(page.getByRole("list", { name: "Problems" })).toContainText(/rate_limt/);
  await expect(page.getByRole("button", { name: /^Apply v\d+$/ })).toBeDisabled();
  await page.getByRole("button", { name: "Discard draft" }).click();
  await expect(page.getByRole("list", { name: "Problems" })).toHaveCount(0);
});

test("a rule edit is validated, diffed, applied with If-Match and rolled back", async ({
  page,
}) => {
  await page.goto("/rules?route=%2Forders");
  await expect(page.locator(".monaco-editor")).toBeVisible();
  const title = page.getByRole("heading", { level: 2, name: /^v\d+ (live|→ v\d+)$/ });
  await expect(title).toHaveText(/v\d+ live/);
  const live = Number(/v(\d+)/.exec((await title.textContent()) ?? "")?.[1]);

  // Inject 300 ms on 10% of /orders.
  await caretAfter(page, "upstream: healthy");
  await page.keyboard.press("Enter");
  await page.keyboard.insertText("faults: [ { type: delay, ms: 300, probability: 0.1 } ]");
  await expect(page.getByRole("status").filter({ hasText: "No problems found" })).toBeAttached();
  await expect(page.getByLabel(`Unified diff against live v${live}`)).toContainText("delay");
  await expect(title).toHaveText(`v${live} → v${live + 1}`);

  // A note in Turkish: sent as an RFC 8187 value, never a raw non-Latin-1 header.
  await page.getByLabel("Note stored with the version (optional)").fill("kuralı güncelle");
  await page.getByRole("button", { name: `Apply v${live + 1}` }).click();
  await expect(page.getByRole("status").filter({ hasText: `v${live + 1} is live` })).toBeVisible();
  const applied = await page.request.get("/api/admin/rules");
  const doc = (await applied.json()) as {
    version: number;
    rules: { routes: { match: { path_prefix: string }; faults?: unknown[] }[] };
  };
  expect(doc.version).toBe(live + 1);
  // The engine decodes the RFC 8187 header the dashboard sends and stores the text.
  expect((doc as unknown as { note?: string }).note).toBe("kuralı güncelle");
  expect(doc.rules.routes.find((r) => r.match.path_prefix === "/orders")?.faults).toHaveLength(1);

  // Roll back to the version before the edit.
  await page.getByRole("button", { name: `Roll back to v${live}` }).click();
  await expect(page.getByRole("status").filter({ hasText: /Rolled back/ })).toBeVisible();
  const after = (await (await page.request.get("/api/admin/rules")).json()) as typeof doc;
  expect(after.version).toBe(live + 2);
  expect(
    after.rules.routes.find((r) => r.match.path_prefix === "/orders")?.faults ?? [],
  ).toHaveLength(0);
});

test("a stale base version is refused with a conflict", async ({ request }) => {
  const cur = (await (await request.get("/api/admin/rules")).json()) as {
    version: number;
    rules: Record<string, unknown>;
  };
  const res = await request.put("/api/admin/rules", {
    headers: {
      "Content-Type": "application/json",
      "Sec-Fetch-Site": "same-origin",
      "If-Match": `"${cur.version + 5}"`,
    },
    data: cur.rules,
  });
  expect(res.status()).toBe(409);
});
