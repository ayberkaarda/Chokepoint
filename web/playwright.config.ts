import { defineConfig } from "@playwright/test";

// Not run in CI yet: invoke manually with `pnpm e2e` (headless).
export default defineConfig({
  testDir: "./e2e",
  use: { baseURL: "http://127.0.0.1:3000", headless: true },
  webServer: {
    command: "pnpm build && pnpm start",
    url: "http://127.0.0.1:3000/api/health",
    reuseExistingServer: true,
    timeout: 180_000,
  },
});
