// Runs `next dev` or `next start` on 127.0.0.1 unless -H/--hostname names
// another address, and passes the address on in HOSTNAME: the dashboard adds
// the admin token only while it listens on loopback or has its host names
// configured (lib/server/guards.ts, exposureProblem).
import { spawn } from "node:child_process";
import { createRequire } from "node:module";

const require = createRequire(import.meta.url);
const [command, ...args] = process.argv.slice(2);
if (command !== "dev" && command !== "start") {
  console.error("usage: node scripts/next.mjs dev|start [next options]");
  process.exit(2);
}
let host = "127.0.0.1";
const flag = args.findIndex((a) => a === "-H" || a === "--hostname");
const inline = args.find((a) => a.startsWith("--hostname="));
if (flag >= 0 && args[flag + 1]) host = args[flag + 1];
else if (inline) host = inline.slice("--hostname=".length);
else args.push("-H", host);

const child = spawn(process.execPath, [require.resolve("next/dist/bin/next"), command, ...args], {
  stdio: "inherit",
  env: { ...process.env, HOSTNAME: host },
});
for (const sig of ["SIGINT", "SIGTERM"]) process.on(sig, () => child.kill(sig));
child.on("exit", (code, signal) => process.exit(code ?? (signal ? 1 : 0)));
