"use client";

import { useLayoutEffect, useRef, useState, useSyncExternalStore } from "react";

/** Width of an element in CSS pixels, kept current with a ResizeObserver. */
export function useWidth<T extends HTMLElement>(): [React.RefObject<T | null>, number] {
  const ref = useRef<T>(null);
  // Without ResizeObserver (tests) charts render at a fixed width.
  const [width, setWidth] = useState(() => (typeof ResizeObserver === "undefined" ? 800 : 0));
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el || typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver((entries) => {
      const w = Math.round(entries[0]?.contentRect.width ?? 0);
      setWidth((prev) => (prev === w ? prev : w));
    });
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  return [ref, width];
}

const QUERY = "(prefers-reduced-motion: reduce)";

function subscribeMotion(fn: () => void): () => void {
  if (typeof window === "undefined" || !window.matchMedia) return () => {};
  const mq = window.matchMedia(QUERY);
  mq.addEventListener?.("change", fn);
  return () => mq.removeEventListener?.("change", fn);
}

export function usePrefersReducedMotion(): boolean {
  return useSyncExternalStore(
    subscribeMotion,
    () =>
      typeof window !== "undefined" && window.matchMedia ? window.matchMedia(QUERY).matches : false,
    () => false,
  );
}
