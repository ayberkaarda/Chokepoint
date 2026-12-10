import { checkReadSite, hostAllowed } from "@/lib/server/guards";
import { liveHub } from "@/lib/server/live";
import { streamSubscriber } from "@/lib/server/live-hub";

export const dynamic = "force-dynamic";

const HEARTBEAT_MS = 15_000;

/**
 * Server-sent events: one stats frame per second, relayed from the admin
 * WebSocket with the token added server-side. The stream ends when the
 * browser leaves (request aborted or stream cancelled).
 */
export function GET(req: Request): Response {
  if (!hostAllowed(req.headers.get("host"))) {
    return Response.json({ error: "host not allowed" }, { status: 403 });
  }
  const site = checkReadSite(req.headers);
  if (!site.ok) return Response.json({ error: site.error }, { status: site.status });
  const hub = liveHub();
  let cleanup = () => {};
  const stream = new ReadableStream<Uint8Array>(
    {
      start(controller) {
        let done = false;
        const sub = streamSubscriber(controller, () => cleanup());
        const unsubscribe = hub.subscribe(sub);
        const enc = new TextEncoder();
        const beat = setInterval(() => {
          try {
            if ((controller.desiredSize ?? 0) > 0) controller.enqueue(enc.encode(": ping\n\n"));
          } catch {
            cleanup();
          }
        }, HEARTBEAT_MS);
        cleanup = () => {
          if (done) return;
          done = true;
          clearInterval(beat);
          unsubscribe();
          req.signal.removeEventListener("abort", onAbort);
        };
        const onAbort = () => {
          cleanup();
          try {
            controller.close();
          } catch {
            // already closed
          }
        };
        req.signal.addEventListener("abort", onAbort);
      },
      cancel() {
        cleanup();
      },
    },
    { highWaterMark: 8 },
  );
  return new Response(stream, {
    headers: {
      "Content-Type": "text/event-stream; charset=utf-8",
      "Cache-Control": "no-store, no-transform",
      "X-Accel-Buffering": "no",
    },
  });
}
