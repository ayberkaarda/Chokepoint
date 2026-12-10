"use client";

import { useEffect, useSyncExternalStore } from "react";
import { liveStore, type LiveSnapshot } from "./live-store";

/** The live stream snapshot; opens the shared stream while mounted. */
export function useLive(): LiveSnapshot {
  useEffect(() => liveStore.retain(), []);
  return useSyncExternalStore(
    liveStore.subscribe,
    liveStore.getSnapshot,
    liveStore.getServerSnapshot,
  );
}
