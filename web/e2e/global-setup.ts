import { spawn } from "node:child_process";
import path from "node:path";

// Starts the demo traffic driver for the whole run and stops it afterwards,
// so the flow canvas, captures and charts have live data.
export default async function globalSetup() {
  if (process.env.E2E_NO_TRAFFIC) return;
  const target = process.env.E2E_PROXY_URL ?? "http://127.0.0.1:8080";
  const child = spawn(
    process.execPath,
    [
      path.join(__dirname, "..", "scripts", "demo-traffic.mjs"),
      "--target",
      target,
      "--seconds",
      "900",
    ],
    { stdio: "ignore" },
  );
  // Give the dashboard a few seconds of traffic before the first test.
  await new Promise((r) => setTimeout(r, 6000));
  return async () => {
    child.kill();
  };
}
