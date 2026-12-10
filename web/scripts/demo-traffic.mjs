#!/usr/bin/env node
// Demo traffic for the dashboard: steady open-model load on the demo routes
// of deploy/chokepoint/rules.yaml, so the flow canvas, captures and charts
// have something to show. Used by the e2e tests and the screenshot script.
//
//   node scripts/demo-traffic.mjs [--target http://127.0.0.1:8080] [--seconds 0] [--scale 1]
//
// --seconds 0 runs until interrupted. --scale multiplies every rate.
import http from "node:http";

const args = new Map();
for (let i = 2; i < process.argv.length; i += 2) {
  args.set(process.argv[i].replace(/^--/, ""), process.argv[i + 1]);
}
const target = new URL(args.get("target") ?? process.env.DEMO_TARGET ?? "http://127.0.0.1:8080");
const seconds = Number(args.get("seconds") ?? 0);
const scale = Number(args.get("scale") ?? 1);

const agent = new http.Agent({ keepAlive: true, maxSockets: 256 });

// /orders is limited to 100 req/s per X-Api-Key: four keys stay under it and
// one runs a little over, so the limiter drains a few req/s.
const profiles = [
  ...["shop-web", "shop-ios", "shop-android", "partner"].map((key) => ({
    rate: 70,
    method: "GET",
    path: () => `/orders/ord_${Math.floor(Math.random() * 9000 + 1000)}`,
    headers: { "X-Api-Key": key },
  })),
  {
    rate: 110,
    method: "POST",
    path: () => "/orders",
    headers: { "X-Api-Key": "batch-import", "Content-Type": "application/json" },
    body: () =>
      JSON.stringify({
        customer: `cus_${Math.floor(Math.random() * 9000 + 1000)}`,
        items: [{ sku: "CAT-1182", qty: 1 + Math.floor(Math.random() * 3) }],
        currency: "EUR",
      }),
  },
  { rate: 150, method: "GET", path: () => `/search?q=item-${Math.floor(Math.random() * 50)}` },
  // Hedged route (M7): a tail upstream where 2% of answers take 300 ms.
  {
    rate: 120,
    method: "GET",
    path: () => `/catalog/items/CAT-${Math.floor(Math.random() * 9000 + 1000)}`,
  },
  {
    rate: 60,
    method: "POST",
    path: () => "/payments",
    headers: { "Content-Type": "application/json" },
    body: () => JSON.stringify({ amount: 1999, currency: "EUR" }),
  },
];

let sent = 0;
let failed = 0;
const started = Date.now();

function fire(p) {
  const body = p.body ? p.body() : undefined;
  const req = http.request(
    {
      host: target.hostname,
      port: target.port || 80,
      method: p.method,
      path: p.path(),
      agent,
      headers: {
        ...(p.headers ?? {}),
        ...(body ? { "Content-Length": Buffer.byteLength(body) } : {}),
      },
      timeout: 5000,
    },
    (res) => {
      res.resume();
    },
  );
  req.on("error", () => {
    failed++;
  });
  req.on("timeout", () => req.destroy());
  if (body) req.write(body);
  req.end();
  sent++;
}

// Every 50 ms, send what each profile owes since the start (open model).
const owed = profiles.map(() => 0);
const timer = setInterval(() => {
  const elapsed = (Date.now() - started) / 1000;
  profiles.forEach((p, i) => {
    const due = Math.floor(elapsed * p.rate * scale);
    for (; owed[i] < due; owed[i]++) fire(p);
  });
  if (seconds > 0 && elapsed >= seconds) stop();
}, 50);

const report = setInterval(() => {
  process.stdout.write(`sent ${sent}, failed ${failed}\n`);
}, 10_000);

function stop() {
  clearInterval(timer);
  clearInterval(report);
  agent.destroy();
  process.stdout.write(`done: sent ${sent}, failed ${failed}\n`);
  process.exit(0);
}
process.on("SIGINT", stop);
process.on("SIGTERM", stop);
