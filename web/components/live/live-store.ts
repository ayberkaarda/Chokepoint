"use client";

import { getJson, routeSegment } from "@/lib/api/client";
import type { SeriesResponse, StatsFrame } from "@/lib/api/types";
import { backfillSeries, momentFromFrame, upsertMoment, type Moment } from "@/lib/live/moments";

export type LiveStatus = "connecting" | "live" | "down" | "closed";

export interface LiveSnapshot {
  status: LiveStatus;
  latest?: StatsFrame;
  moments: Moment[];
  /** Bumped on every change, for cheap equality checks. */
  rev: number;
}

type Listener = () => void;

/**
 * Client store for the live stream: one EventSource per tab, shared by every
 * component through useSyncExternalStore.
 */
export class LiveStore {
  private snap: LiveSnapshot = { status: "connecting", moments: [], rev: 0 };
  private listeners = new Set<Listener>();
  private es: EventSource | undefined;
  private backfilled = new Set<string>();
  private refs = 0;

  getSnapshot = (): LiveSnapshot => this.snap;
  getServerSnapshot = (): LiveSnapshot => SERVER_SNAPSHOT;

  subscribe = (fn: Listener): (() => void) => {
    this.listeners.add(fn);
    return () => this.listeners.delete(fn);
  };

  private set(patch: Partial<LiveSnapshot>) {
    this.snap = { ...this.snap, ...patch, rev: this.snap.rev + 1 };
    for (const l of this.listeners) l();
  }

  /** Opens the stream on first use; closes it when the last user leaves. */
  retain(): () => void {
    this.refs++;
    if (!this.es) this.open();
    return () => {
      this.refs--;
      if (this.refs === 0) {
        this.es?.close();
        this.es = undefined;
      }
    };
  }

  private open() {
    const es = new EventSource("/api/live");
    this.es = es;
    es.onmessage = (ev) => {
      let frame: StatsFrame;
      try {
        frame = JSON.parse(ev.data as string) as StatsFrame;
      } catch {
        return;
      }
      if (frame.type !== "stats") return;
      this.set({ latest: frame, moments: upsertMoment(this.snap.moments, momentFromFrame(frame)) });
      for (const r of frame.routes)
        if (!this.backfilled.has(r.route) && r.minute.count > 0) void this.backfill(r.route);
    };
    es.addEventListener("status", (ev) => {
      try {
        const { state } = JSON.parse((ev as MessageEvent).data as string) as { state: LiveStatus };
        this.set({ status: state === "closed" ? "down" : state });
      } catch {
        // ignore malformed status
      }
    });
    es.onerror = () => {
      // EventSource reconnects by itself; show the gap meanwhile.
      if (this.snap.status !== "down") this.set({ status: "connecting" });
    };
  }

  private async backfill(route: string) {
    this.backfilled.add(route);
    try {
      const { data } = await getJson<SeriesResponse>(
        `/stats/routes/${routeSegment(route)}/series`,
        {
          seconds: 300,
        },
      );
      this.set({ moments: backfillSeries(this.snap.moments, route, data.points) });
    } catch {
      this.backfilled.delete(route);
    }
  }
}

const SERVER_SNAPSHOT: LiveSnapshot = { status: "connecting", moments: [], rev: 0 };

export const liveStore = new LiveStore();
