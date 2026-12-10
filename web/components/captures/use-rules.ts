"use client";

import { useEffect, useState } from "react";
import { getJson } from "@/lib/api/client";
import type { FaultRule, RouteRule, RulesVersion } from "@/lib/api/types";

/** The rules in force, fetched once per mount (for upstream names and fault settings). */
export function useRules(): RulesVersion | undefined {
  const [rules, setRules] = useState<RulesVersion>();
  useEffect(() => {
    let live = true;
    getJson<RulesVersion>("/rules").then(
      (a) => live && setRules(a.data),
      () => undefined,
    );
    return () => {
      live = false;
    };
  }, []);
  return rules;
}

export function routeRule(rules: RulesVersion | undefined, route: string): RouteRule | undefined {
  return rules?.rules?.routes.find((r) => r.match.path_prefix === route);
}

/** The first delay fault of a route, if its rules have one. */
export function delayFault(rules: RulesVersion | undefined, route: string): FaultRule | undefined {
  return routeRule(rules, route)?.faults?.find((f) => f.type === "delay");
}
