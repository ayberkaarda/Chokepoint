import { defineConfig } from "@playwright/test";

// End-to-end tests against a running Compose stack (not run in CI):
//
//   docker compose -f deploy/docker-compose.yml up -d --build --wait
//   cd web && pnpm e2e
//
// E2E_BASE_URL is the dashboard, E2E_PROXY_URL the data plane the demo
// traffic is sent to while the tests run. Always headless.
export default defineConfig({
  testDir: "./e2e",
  timeout: 90_000,
  expect: { timeout: 15_000 },
  fullyParallel: false,
  workers: 1,
  retries: 0,
  reporter: [["list"]],
  globalSetup: "./e2e/global-setup.ts",
  use: {
    baseURL: process.env.E2E_BASE_URL ?? "http://127.0.0.1:3000",
    headless: true,
    viewport: { width: 1600, height: 1000 },
    trace: "retain-on-failure",
  },
});
