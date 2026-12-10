import "server-only";
import WebSocket from "ws";
import type { PolicySnapshot } from "@/lib/api/types";
import { adminWsUrl, authHeaders } from "./admin";
import { LiveHub, type Connect } from "./live-hub";
import { getPolicy } from "./policy";

const MAX_FRAME = 4 << 20; // frames are a few KiB per route

let latestPolicy: PolicySnapshot = { source: "none", routes: {} };

const connect: Connect = (h) => {
  const ws = new WebSocket(adminWsUrl(), {
    headers: authHeaders(),
    maxPayload: MAX_FRAME,
    handshakeTimeout: 5000,
  });
  ws.on("open", h.onOpen);
  ws.on("message", (data, isBinary) => {
    if (!isBinary) h.onMessage(data.toString());
  });
  ws.on("close", h.onClose);
  ws.on("error", () => {
    // "close" follows every error
  });
  return { close: () => ws.close(1000) };
};

/** Adds the latest policy figures to a frame; drops anything that is not a stats frame. */
export function enrichFrame(raw: string, policy: PolicySnapshot): string | null {
  let frame: { type?: unknown };
  try {
    frame = JSON.parse(raw) as { type?: unknown };
  } catch {
    return null;
  }
  if (frame === null || typeof frame !== "object" || frame.type !== "stats") return null;
  return JSON.stringify({ ...frame, policy });
}

const transform = (raw: string): string | null => {
  void getPolicy().then(
    (p) => (latestPolicy = p),
    () => undefined,
  );
  return enrichFrame(raw, latestPolicy);
};

const g = globalThis as unknown as { __chokepointHub?: LiveHub };

export function liveHub(): LiveHub {
  g.__chokepointHub ??= new LiveHub({ connect, transform });
  return g.__chokepointHub;
}
