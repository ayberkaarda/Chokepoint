"use client";

import { useEffect, useState } from "react";
import { getJson } from "@/lib/api/client";
import type { RulesVersion } from "@/lib/api/types";

interface RulesState {
  data?: RulesVersion;
  error?: string;
  loading: boolean;
}

/**
 * The rule set in force. Refetched whenever `version` (the rules version the
 * live frames report) moves past the loaded one.
 */
export function useRules(version?: number): RulesState & { reload: () => void } {
  const [state, setState] = useState<RulesState>({ loading: true });
  const [nonce, setNonce] = useState(0);
  const loaded = state.data?.version;

  useEffect(() => {
    if (version !== undefined && loaded === version && nonce === 0) return;
    let alive = true;
    getJson<RulesVersion>("/rules").then(
      ({ data }) => alive && setState({ data, loading: false }),
      (e: unknown) =>
        alive &&
        setState((s) => ({
          ...s,
          loading: false,
          error: e instanceof Error ? e.message : "failed",
        })),
    );
    return () => {
      alive = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [version, nonce]);

  return { ...state, reload: () => setNonce((n) => n + 1) };
}
