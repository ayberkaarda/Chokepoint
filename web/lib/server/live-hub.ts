// Fan-out of the admin /ws stream to the dashboard's browsers.
//
// One upstream WebSocket is shared by every browser (the admin API serves at
// most 32 clients and needs the bearer token, which browsers never see). It
// opens with the first subscriber, reconnects with back-off while anyone
// listens, and closes a few seconds after the last one leaves.
//
// Backpressure: each subscriber reports whether it can take a chunk. A frame
// for a subscriber that cannot take it is dropped (frames are snapshots, the
// next one supersedes it); a subscriber that drops too many in a row is
// closed so a stalled tab cannot pin memory.

export interface UpstreamSocket {
  close(): void;
}

export interface SocketHandlers {
  onOpen(): void;
  onMessage(data: string): void;
  onClose(): void;
}

export type Connect = (handlers: SocketHandlers) => UpstreamSocket;

export interface Subscriber {
  /** Offers one SSE chunk; returns false when the subscriber is full. */
  offer(chunk: string): boolean;
  /** Ends the subscriber's stream. */
  end(reason: string): void;
}

export type LiveState = "connecting" | "live" | "down";

export interface HubOptions {
  connect: Connect;
  /** Turns one upstream frame into the data sent to browsers (or null to skip). */
  transform?: (raw: string) => string | null;
  idleCloseMs?: number;
  maxDrops?: number;
  backoffMs?: readonly number[];
  timers?: {
    set: (fn: () => void, ms: number) => unknown;
    clear: (h: unknown) => void;
  };
}

export const sseEvent = (event: string | null, data: string): string =>
  (event ? `event: ${event}\n` : "") + `data: ${data}\n\n`;

export class LiveHub {
  private subs = new Map<Subscriber, { drops: number }>();
  private socket: UpstreamSocket | undefined;
  private state: LiveState = "down";
  private attempt = 0;
  private retryTimer: unknown;
  private idleTimer: unknown;
  private lastFrame: string | undefined;
  private readonly opts: Required<Omit<HubOptions, "transform">> & Pick<HubOptions, "transform">;

  constructor(opts: HubOptions) {
    this.opts = {
      idleCloseMs: 5000,
      maxDrops: 10,
      backoffMs: [1000, 2000, 5000, 10000],
      timers: { set: (fn, ms) => setTimeout(fn, ms), clear: (h) => clearTimeout(h as never) },
      ...opts,
    };
  }

  get subscriberCount(): number {
    return this.subs.size;
  }

  get connected(): boolean {
    return this.socket !== undefined;
  }

  subscribe(sub: Subscriber): () => void {
    this.subs.set(sub, { drops: 0 });
    if (this.idleTimer !== undefined) {
      this.opts.timers.clear(this.idleTimer);
      this.idleTimer = undefined;
    }
    sub.offer(
      sseEvent("status", JSON.stringify({ state: this.socket ? this.state : "connecting" })),
    );
    if (this.lastFrame) sub.offer(this.lastFrame);
    if (!this.socket && this.retryTimer === undefined) this.open();
    return () => this.unsubscribe(sub);
  }

  private unsubscribe(sub: Subscriber): void {
    if (!this.subs.delete(sub)) return;
    if (this.subs.size === 0 && this.idleTimer === undefined) {
      this.idleTimer = this.opts.timers.set(() => {
        this.idleTimer = undefined;
        if (this.subs.size === 0) this.shutdown();
      }, this.opts.idleCloseMs);
    }
  }

  private open(): void {
    this.setState("connecting");
    let opened = false;
    let socket: UpstreamSocket | undefined;
    const onClose = () => {
      if (this.socket !== socket) return;
      this.socket = undefined;
      this.setState("down");
      if (!opened) this.attempt++;
      if (this.subs.size > 0) this.scheduleRetry();
    };
    try {
      socket = this.opts.connect({
        onOpen: () => {
          opened = true;
          this.attempt = 0;
          this.setState("live");
        },
        onMessage: (raw) => this.publish(raw),
        onClose,
      });
    } catch {
      // A connect that throws (e.g. a malformed admin URL) counts as a
      // failed attempt: report "down" and retry with back-off.
      this.socket = undefined;
      this.setState("down");
      this.attempt++;
      if (this.subs.size > 0) this.scheduleRetry();
      return;
    }
    this.socket = socket;
  }

  private scheduleRetry(): void {
    const b = this.opts.backoffMs;
    const ms = b[Math.min(this.attempt, b.length - 1)] ?? 1000;
    this.retryTimer = this.opts.timers.set(() => {
      this.retryTimer = undefined;
      if (this.subs.size > 0 && !this.socket) this.open();
    }, ms);
  }

  private shutdown(): void {
    if (this.retryTimer !== undefined) {
      this.opts.timers.clear(this.retryTimer);
      this.retryTimer = undefined;
    }
    const s = this.socket;
    this.socket = undefined;
    this.lastFrame = undefined;
    this.state = "down";
    s?.close();
  }

  private setState(state: LiveState): void {
    this.state = state;
    this.broadcast(sseEvent("status", JSON.stringify({ state })), false);
  }

  private publish(raw: string): void {
    const data = this.opts.transform ? this.opts.transform(raw) : raw;
    if (data === null) return;
    const chunk = sseEvent(null, data);
    this.lastFrame = chunk;
    this.broadcast(chunk, true);
  }

  private broadcast(chunk: string, droppable: boolean): void {
    for (const [sub, st] of this.subs) {
      if (sub.offer(chunk)) {
        st.drops = 0;
        continue;
      }
      if (!droppable) continue;
      st.drops++;
      if (st.drops >= this.opts.maxDrops) {
        this.subs.delete(sub);
        sub.end("too slow");
        if (this.subs.size === 0) this.unsubscribeIdle();
      }
    }
  }

  private unsubscribeIdle(): void {
    if (this.idleTimer === undefined) {
      this.idleTimer = this.opts.timers.set(() => {
        this.idleTimer = undefined;
        if (this.subs.size === 0) this.shutdown();
      }, this.opts.idleCloseMs);
    }
  }
}

/**
 * Wraps a subscriber around a ReadableStream controller with a small bounded
 * queue: desiredSize <= 0 means the browser is not reading fast enough.
 */
export function streamSubscriber(
  controller: ReadableStreamDefaultController<Uint8Array>,
  onEnd: () => void,
): Subscriber {
  const enc = new TextEncoder();
  let closed = false;
  return {
    offer(chunk) {
      if (closed) return true;
      if ((controller.desiredSize ?? 0) <= 0) return false;
      try {
        controller.enqueue(enc.encode(chunk));
        return true;
      } catch {
        closed = true;
        onEnd();
        return true;
      }
    },
    end(reason) {
      if (closed) return;
      closed = true;
      try {
        controller.enqueue(
          enc.encode(sseEvent("status", JSON.stringify({ state: "closed", reason }))),
        );
        controller.close();
      } catch {
        // already closed by the client
      }
      onEnd();
    },
  };
}
