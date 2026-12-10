import type { RuleSet } from "@/lib/api/types";

/**
 * The rule set without the faults of one route: what "Pause this fault"
 * applies. Returns undefined when the route has no faults.
 */
export function withoutFaults(rules: RuleSet, route: string): RuleSet | undefined {
  let changed = false;
  const routes = rules.routes.map((r) => {
    if (r.match.path_prefix !== route || !r.faults?.length) return r;
    changed = true;
    const { faults: _faults, ...rest } = r;
    void _faults;
    return rest;
  });
  if (!changed) return undefined;
  const { version: _v, ...doc } = rules;
  void _v;
  return { ...doc, routes };
}
