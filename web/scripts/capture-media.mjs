#!/usr/bin/env node
// Captures the README screenshots and the frames of the demo GIF from a
// running stack, headless. Run demo-traffic.mjs alongside it.
//
//   node scripts/capture-media.mjs screens --base http://127.0.0.1:3000 --out ../docs/images/screens
//   node scripts/capture-media.mjs frames  --base http://127.0.0.1:3000 --out <dir>
//
// The frames are assembled into docs/images/demo.gif with ffmpeg (see the
// web report); this script never opens a visible window.
import { createRequire } from "node:module";
import fs from "node:fs";
import path from "node:path";

const require = createRequire(import.meta.url);
const { chromium } = require("@playwright/test");

const mode = process.argv[2];
const args = new Map();
for (let i = 3; i < process.argv.length; i += 2)
  args.set(process.argv[i].replace(/^--/, ""), process.argv[i + 1]);
const base = args.get("base") ?? "http://127.0.0.1:3000";
const out = path.resolve(args.get("out") ?? ".");
fs.mkdirSync(out, { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function api(page, method, p, body, headers = {}) {
  return page.evaluate(
    async ({ method, p, body, headers }) => {
      const res = await fetch(`/api/admin${p}`, {
        method,
        headers: { "Content-Type": "application/json", ...headers },
        body: method === "GET" ? undefined : JSON.stringify(body ?? {}),
      });
      return {
        status: res.status,
        etag: res.headers.get("etag"),
        json: await res.json().catch(() => null),
      };
    },
    { method, p, body, headers },
  );
}

/** Puts a delay fault on /orders (as the demo's rule edit does) unless one is there. */
export async function ensureOrdersFault(page, faults) {
  const cur = await api(page, "GET", "/rules");
  const rules = cur.json.rules;
  const r = rules.routes.find((x) => x.match.path_prefix === "/orders");
  if (JSON.stringify(r.faults ?? []) === JSON.stringify(faults)) return cur.json.version;
  r.faults = faults;
  delete rules.version;
  const res = await api(page, "PUT", "/rules", rules, {
    "If-Match": `"${cur.json.version}"`,
    "X-Chokepoint-Note": "demo: faults on /orders",
  });
  return res.json?.version;
}

async function screens() {
  const browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ viewport: { width: 1600, height: 1000 } });
  await page.goto(base + "/");
  await ensureOrdersFault(page, [
    { type: "delay", ms: 300, probability: 0.1 },
    { type: "status", code: 503, probability: 0.02 },
  ]);
  // Let the histogram fill with the fault and the metrics catch up.
  await sleep(25_000);

  // The capture ring turns over in seconds under demo traffic: a URL may be a
  // function so its capture id is chosen just before the page opens.
  const only = args.get("only")?.split(",");
  const shot = async (name, url, prepare, fullPage = true, wait = 6000) => {
    if (only && !only.some((o) => name.startsWith(o))) return;
    const u = typeof url === "function" ? await url() : url;
    await page.goto(base + u, { waitUntil: "domcontentloaded" });
    await sleep(wait);
    if (prepare) await prepare(page);
    await page.mouse.move(0, 0);
    await page.screenshot({ path: path.join(out, name), fullPage });
    console.log("saved", name);
  };

  await shot("01-traffic-wall.png", "/", async (p) => {
    await p.getByRole("button", { name: /^Route \/orders,/ }).click();
    await p.getByRole("button", { name: /^Fault injector:/ }).click();
    await sleep(1500);
  });
  await shot("02-route-detail.png", "/routes/%2Forders");
  await shot("03-rule-editor.png", "/rules?route=%2Forders", async (p) => {
    await draftRuleEdit(p);
    await sleep(2500);
  });
  const held = () => latestCapture(page, "route:/orders method:POST latency:>250ms");
  await shot(
    "04-capture-explorer.png",
    async () => `/captures?q=${encodeURIComponent("route:/orders")}&id=${await held()}`,
    undefined,
    false,
  );
  await shot(
    "05-replay-diff.png",
    async () => `/captures/${await held()}`,
    async (p) => {
      await editAndReplay(p);
      await sleep(2500);
    },
    true,
    2500,
  );
  await shot("06-load-run.png", "/load");
  await browser.close();
}

async function latestCapture(page, q) {
  for (let i = 0; i < 20; i++) {
    const r = await api(page, "GET", `/captures?q=${encodeURIComponent(q)}&limit=1`);
    const id = r.json?.captures?.[0]?.id;
    if (id) return id;
    await sleep(1000);
  }
  throw new Error("no capture for " + q);
}

/** In the rule editor: halve the delay probability and drop the 503 fault (a draft). */
async function draftRuleEdit(page) {
  const line = (text) => page.locator(".monaco-editor .view-line", { hasText: text }).first();
  await line("type: delay").waitFor();
  await line("type: delay").click();
  await page.keyboard.press("End");
  await page.keyboard.press("Shift+Home");
  await page.keyboard.insertText("- { type: delay, ms: 300, probability: 0.05 }");
  await line("code: 503").click();
  await page.keyboard.press("Control+Shift+k");
}

/** In the replay drawer: change the order's quantity and replay. */
async function editAndReplay(page) {
  const body = page.locator("#replay-body");
  const text = await body.inputValue();
  await body.fill(text.replace(/"qty":\s*\d+/, '"qty": 5'));
  await page.getByRole("button", { name: "Replay request" }).click();
  await page.getByRole("heading", { name: "Response diff" }).waitFor({ timeout: 15000 });
}

async function frames() {
  const browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
  let n = 0;
  const grab = async (seconds, fps = 5, during) => {
    const total = Math.round(seconds * fps);
    for (let i = 0; i < total; i++) {
      const t = Date.now();
      if (during) await during(i, total);
      await page.screenshot({ path: path.join(out, `f${String(n++).padStart(4, "0")}.png`) });
      const left = 1000 / fps - (Date.now() - t);
      if (left > 0) await sleep(left);
    }
  };
  const go = async (url) => {
    await page.goto(base + url, { waitUntil: "domcontentloaded" });
    await sleep(4500);
  };

  // Start without faults on /orders.
  await page.goto(base + "/");
  await ensureOrdersFault(page, []);
  await sleep(8000);

  // 1. Traffic wall, live.
  await go("/");
  await grab(3);

  // 2. Rule edit adds a fault: the histogram grows a hump.
  await go("/rules?route=%2Forders");
  await grab(0.6);
  const healthy = page.locator(".monaco-editor .view-line", { hasText: "upstream: healthy" });
  await healthy.first().click();
  await page.keyboard.press("End");
  await page.keyboard.press("Enter");
  await page.keyboard.insertText("faults: [ { type: delay, ms: 300, probability: 0.1 } ]");
  await sleep(1200);
  await grab(1);
  await page.getByRole("button", { name: /^Apply v\d+$/ }).click();
  await grab(0.8);
  await go("/routes/%2Forders");
  await sleep(6000);
  await grab(2.6);

  // 3. Breaker on /payments: the wall, the shed drain.
  await go("/");
  await page.getByRole("button", { name: /^Circuit breaker:/ }).click();
  await grab(2.6);

  // 4. Capture → replay → diff.
  const id = await latestCapture(page, "route:/orders method:POST");
  await go(`/captures?q=${encodeURIComponent("route:/orders method:POST")}&id=${id}`);
  await grab(1.4);
  await go(`/captures/${id}`);
  await grab(0.8);
  await editAndReplay(page);
  await sleep(800);
  await grab(2);

  // 5. Ramp with the breaking point, scrubbed.
  await go("/load");
  const slider = page.getByRole("slider", { name: "Moment of the run" });
  await slider.focus();
  await page.keyboard.press("Home");
  await grab(3.4, 5, async () => {
    for (let k = 0; k < 2; k++) await page.keyboard.press("ArrowRight");
  });

  await ensureOrdersFault(page, []);
  await browser.close();
  console.log(`${n} frames in ${out}`);
}

if (mode === "screens") await screens();
else if (mode === "frames") await frames();
else {
  console.error("usage: capture-media.mjs screens|frames --base URL --out DIR");
  process.exit(2);
}
