import { describe, expect, it, vi } from "vitest";
import {
  LiveHub,
  sseEvent,
  streamSubscriber,
  type SocketHandlers,
  type Subscriber,
} from "./live-hub";

function fakeTimers() {
  const pending = new Map<number, { fn: () => void; ms: number }>();
  let id = 0;
  return {
    timers: {
      set: (fn: () => void, ms: number) => {
        pending.set(++id, { fn, ms });
        return id;
      },
      clear: (h: unknown) => void pending.delete(h as number),
    },
    runAll() {
      const list = [...pending.entries()];
      pending.clear();
      for (const [, t] of list) t.fn();
    },
    get size() {
      return pending.size;
    },
  };
}

function setup(opts: { maxDrops?: number } = {}) {
  const sockets: { h: SocketHandlers; closed: boolean }[] = [];
  const t = fakeTimers();
  const hub = new LiveHub({
    connect: (h) => {
      const s = { h, closed: false };
      sockets.push(s);
      return { close: () => (s.closed = true) };
    },
    transform: (raw) => (raw.includes('"stats"') ? raw : null),
    timers: t.timers,
    maxDrops: opts.maxDrops ?? 3,
    idleCloseMs: 5000,
  });
  return { hub, sockets, t };
}

function sub(accept = () => true) {
  const got: string[] = [];
  const end = vi.fn();
  const s: Subscriber = {
    offer: (c) => {
      if (!accept()) return false;
      got.push(c);
      return true;
    },
    end,
  };
  return { s, got, end };
}

describe("LiveHub", () => {
  it("opens one upstream socket for many subscribers and fans frames out", () => {
    const { hub, sockets } = setup();
    const a = sub();
    const b = sub();
    hub.subscribe(a.s);
    hub.subscribe(b.s);
    expect(sockets).toHaveLength(1);
    sockets[0]!.h.onOpen();
    sockets[0]!.h.onMessage('{"type":"stats","n":1}');
    expect(a.got.at(-1)).toBe(sseEvent(null, '{"type":"stats","n":1}'));
    expect(b.got.at(-1)).toBe(sseEvent(null, '{"type":"stats","n":1}'));
    expect(a.got.some((c) => c.includes('"state":"live"'))).toBe(true);
  });

  it("skips frames the transform rejects", () => {
    const { hub, sockets } = setup();
    const a = sub();
    hub.subscribe(a.s);
    sockets[0]!.h.onMessage("garbage");
    expect(a.got.filter((c) => c.startsWith("data:"))).toHaveLength(0);
  });

  it("sends the last frame to a late subscriber", () => {
    const { hub, sockets } = setup();
    hub.subscribe(sub().s);
    sockets[0]!.h.onMessage('{"type":"stats","n":7}');
    const late = sub();
    hub.subscribe(late.s);
    expect(late.got.some((c) => c.includes('"n":7'))).toBe(true);
  });

  it("drops frames for a full subscriber and ends it after too many drops", () => {
    const { hub, sockets } = setup({ maxDrops: 3 });
    let full = false;
    const slow = sub(() => !full);
    const fast = sub();
    hub.subscribe(slow.s);
    hub.subscribe(fast.s);
    full = true;
    for (let i = 0; i < 3; i++) sockets[0]!.h.onMessage(`{"type":"stats","i":${i}}`);
    expect(slow.end).toHaveBeenCalledWith("too slow");
    expect(fast.got.filter((c) => c.startsWith("data:"))).toHaveLength(3);
    expect(hub.subscriberCount).toBe(1);
  });

  it("resets the drop count when a subscriber catches up", () => {
    const { hub, sockets } = setup({ maxDrops: 3 });
    let full = true;
    const s = sub(() => !full);
    hub.subscribe(s.s);
    sockets[0]!.h.onMessage('{"type":"stats"}');
    sockets[0]!.h.onMessage('{"type":"stats"}');
    full = false;
    sockets[0]!.h.onMessage('{"type":"stats"}');
    full = true;
    sockets[0]!.h.onMessage('{"type":"stats"}');
    sockets[0]!.h.onMessage('{"type":"stats"}');
    expect(s.end).not.toHaveBeenCalled();
  });

  it("closes the upstream socket after the last subscriber leaves the idle period", () => {
    const { hub, sockets, t } = setup();
    const off = hub.subscribe(sub().s);
    off();
    expect(sockets[0]!.closed).toBe(false);
    t.runAll();
    expect(sockets[0]!.closed).toBe(true);
    expect(hub.connected).toBe(false);
  });

  it("keeps the socket when someone resubscribes during the idle period", () => {
    const { hub, sockets, t } = setup();
    hub.subscribe(sub().s)();
    hub.subscribe(sub().s);
    t.runAll();
    expect(sockets[0]!.closed).toBe(false);
    expect(sockets).toHaveLength(1);
  });

  it("reconnects with back-off while subscribers remain", () => {
    const { hub, sockets, t } = setup();
    const a = sub();
    hub.subscribe(a.s);
    sockets[0]!.h.onClose();
    expect(a.got.some((c) => c.includes('"state":"down"'))).toBe(true);
    expect(sockets).toHaveLength(1);
    t.runAll();
    expect(sockets).toHaveLength(2);
  });

  it("does not reconnect when nobody listens", () => {
    const { hub, sockets, t } = setup();
    hub.subscribe(sub().s)();
    t.runAll(); // idle close
    sockets[0]!.h.onClose();
    t.runAll();
    expect(sockets).toHaveLength(1);
  });
});

describe("LiveHub connect failures (W10)", () => {
  it("reports down and retries when connect throws", () => {
    const t = fakeTimers();
    let calls = 0;
    const hub = new LiveHub({
      connect: () => {
        calls++;
        throw new SyntaxError("bad URL");
      },
      timers: t.timers,
    });
    const a = sub();
    expect(() => hub.subscribe(a.s)).not.toThrow();
    expect(a.got.some((c) => c.includes('"state":"down"'))).toBe(true);
    expect(t.size).toBe(1);
    t.runAll();
    expect(calls).toBe(2);
  });
});

describe("streamSubscriber", () => {
  it("refuses chunks when the stream queue is full and closes cleanly", async () => {
    const onEnd = vi.fn();
    let sub!: Subscriber;
    const stream = new ReadableStream<Uint8Array>(
      {
        start(c) {
          sub = streamSubscriber(c, onEnd);
        },
      },
      { highWaterMark: 2 },
    );
    expect(sub.offer("a")).toBe(true);
    expect(sub.offer("b")).toBe(true);
    expect(sub.offer("c")).toBe(false);
    sub.end("bye");
    expect(onEnd).toHaveBeenCalledOnce();
    const reader = stream.getReader();
    const dec = new TextDecoder();
    let text = "";
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      text += dec.decode(value);
    }
    expect(text).toContain("a");
    expect(text).toContain('"reason":"bye"');
  });
});
