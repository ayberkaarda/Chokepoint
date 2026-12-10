"use client";

import Link from "next/link";
import { useLive } from "@/components/live/use-live";
import { useRules } from "@/components/live/use-rules";
import { Page } from "@/components/shell/page";
import { BreakerChip, ErrorState, PageHeader, Skeleton } from "@/components/ui/ui";
import { routeSegment } from "@/lib/api/client";
import { msText, pct, rps } from "@/lib/format";
import s from "./routes.module.css";

export function RouteList() {
  const live = useLive();
  const rules = useRules(live.latest?.rules_version);
  const minute = new Map((live.latest?.routes ?? []).map((r) => [r.route, r.minute]));
  const routes = [
    ...(rules.data?.rules?.routes.map((r) => r.match.path_prefix) ?? []),
    ...[...minute.keys()],
  ].filter((r, i, a) => a.indexOf(r) === i);
  routes.sort((a, b) => (minute.get(b)?.rps ?? 0) - (minute.get(a)?.rps ?? 0));

  return (
    <Page>
      <PageHeader
        kicker="Routes"
        title="Every route"
        context={`Rules v${rules.data?.version ?? "–"}, figures over the last minute. Open a route for its flow, histogram and settings.`}
      />
      {rules.error && !rules.data ? (
        <ErrorState title="The rules could not be loaded">{rules.error}</ErrorState>
      ) : !live.latest ? (
        <Skeleton height={300} />
      ) : (
        <table className={s.table}>
          <thead>
            <tr>
              <th scope="col">Route</th>
              <th scope="col">Upstream</th>
              <th scope="col" className={s.num}>
                Throughput
              </th>
              <th scope="col" className={s.num}>
                p50
              </th>
              <th scope="col" className={s.num}>
                p99
              </th>
              <th scope="col" className={s.num}>
                Errors
              </th>
              <th scope="col">Breaker</th>
            </tr>
          </thead>
          <tbody>
            {routes.map((r) => {
              const m = minute.get(r);
              const rule = rules.data?.rules?.routes.find((x) => x.match.path_prefix === r);
              const breaker = live.latest?.policy?.routes[r]?.breaker;
              return (
                <tr key={r}>
                  <td>
                    <Link href={`/routes/${routeSegment(r)}`}>{r}</Link>
                  </td>
                  <td className="mono c-ink2">{rule?.upstream ?? "–"}</td>
                  <td className={s.num}>{m?.count ? `${rps(m.rps)} rps` : "idle"}</td>
                  <td className={s.num}>{m?.count ? msText(m.p50_ms) : "–"}</td>
                  <td className={s.num}>{m?.count ? msText(m.p99_ms) : "–"}</td>
                  <td
                    className={s.num}
                    style={{ color: m && m.error_rate > 0.05 ? "var(--failed)" : undefined }}
                  >
                    {m?.count ? `${pct(m.error_rate)}%` : "–"}
                  </td>
                  <td>
                    {rule?.breaker ? (
                      <BreakerChip state={breaker} />
                    ) : (
                      <span className="c-ink3">none</span>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
    </Page>
  );
}
