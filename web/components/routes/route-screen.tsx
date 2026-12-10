"use client";

import Link from "next/link";
import { useEffect, useMemo, useState } from "react";
import { Histogram } from "@/components/charts/histogram";
import cs from "@/components/charts/charts.module.css";
import { TimeChart, type ChartEvent } from "@/components/charts/time-chart";
import { faultText } from "@/components/flow/stage-inspector";
import { timeTicks } from "@/components/flow/scrubber";
import { useLive } from "@/components/live/use-live";
import { useRules } from "@/components/live/use-rules";
import { Page } from "@/components/shell/page";
import {
  BreakerChip,
  ButtonLink,
  Chip,
  EmptyState,
  Figure,
  InspectorHead,
  PageHeader,
  Row,
  SectionTitle,
  Skeleton,
} from "@/components/ui/ui";
import { getJson } from "@/lib/api/client";
import type { RouteRule, RulesVersion } from "@/lib/api/types";
import { logDomain } from "@/lib/charts/scale";
import { laneFigures } from "@/lib/flow/model";
import { endpointsOf, hedgeSegments, methodsText, p99Within, statusBars } from "@/lib/flow/route";
import { clock, hhmm, ms, msText, pct, rps } from "@/lib/format";
import { versionChanges } from "@/lib/live/moments";
import { RouteFlow } from "./route-flow";
import s from "./routes.module.css";

const versionCache = new Map<number, RulesVersion>();

/** Rule versions seen in the timeline, fetched once each. */
function useVersions(ids: number[]): Map<number, RulesVersion> {
  const [, bump] = useState(0);
  const key = ids.join(",");
  useEffect(() => {
    let alive = true;
    for (const id of ids) {
      if (versionCache.has(id)) continue;
      getJson<RulesVersion>(`/rules/versions/${id}`).then(
        ({ data }) => {
          versionCache.set(id, data);
          if (alive) bump((n) => n + 1);
        },
        () => undefined,
      );
    }
    return () => {
      alive = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key]);
  return versionCache;
}

function settingsRows(rule: RouteRule) {
  const rows: [string, React.ReactNode][] = [
    [
      "Match",
      <span key="m">
        <span className="mono">path_prefix {rule.match.path_prefix}</span>
        {rule.match.method?.length ? `, ${rule.match.method.join(" ")}` : ""}
      </span>,
    ],
    [
      "Upstream",
      <span key="u" className="mono">
        {rule.upstream}
      </span>,
    ],
    [
      "Rate limit",
      rule.rate_limit
        ? `${rule.rate_limit.algo.replace("_", " ")}, ${rule.rate_limit.limit} per ${rule.rate_limit.window}${rule.rate_limit.key ? ` per ${rule.rate_limit.key}` : ""}`
        : "none",
    ],
    [
      "Breaker",
      rule.breaker
        ? `opens at ${pct(rule.breaker.error_rate, 0)}% errors over ${rule.breaker.min_requests} requests, for ${rule.breaker.open_for}`
        : "none",
    ],
  ];
  if (rule.retry)
    rows.push([
      "Retry",
      `${rule.retry.attempts} attempts, budget ${pct(rule.retry.budget_ratio, 0)}%${rule.retry.on ? `, on ${rule.retry.on.join(" ")}` : ""}`,
    ]);
  if (rule.hedge)
    rows.push([
      "Hedge",
      `after ${rule.hedge.after}, ${rule.hedge.max_extra ?? 1} extra, budget ${pct(rule.hedge.budget_ratio ?? 0.05, 0)}%`,
    ]);
  if (rule.timeout) rows.push(["Timeout", rule.timeout]);
  return rows;
}

export function RouteScreen({ route }: { route: string }) {
  const live = useLive();
  const rules = useRules(live.latest?.rules_version);
  const { moments, latest } = live;
  const rule = rules.data?.rules?.routes.find((r) => r.match.path_prefix === route);
  const snap = latest?.routes.find((r) => r.route === route)?.minute;
  const known = latest ? latest.routes.some((r) => r.route === route) : true;
  const policy = latest?.policy?.routes[route];
  const f = useMemo(
    () =>
      moments.length
        ? laneFigures(moments, moments.length - 1, route, rule, latest?.policy, 5)
        : undefined,
    [moments, route, rule, latest?.policy],
  );
  const endpoints = endpointsOf(rules.data?.rules, rule);
  const ids = useMemo(
    () => [
      ...new Set(moments.map((m) => m.rulesVersion).filter((v): v is number => v !== undefined)),
    ],
    [moments],
  );
  const versions = useVersions(rule?.hedge || ids.length > 1 ? ids : []);
  const segs = hedgeSegments(moments, versions, route);
  const withHedge = p99Within(moments, route, segs, true);
  const without = p99Within(moments, route, segs, false);
  const errRate = snap && snap.count ? snap.errors / snap.count : 0;
  const upstreamHealth: "ok" | "failed" | "idle" =
    f?.breaker === "open" || errRate > 0.1 ? "failed" : f && f.out > 0 ? "ok" : "idle";
  const version = rules.data?.version;
  const delay = rule?.faults?.find((x) => x.type === "delay");

  if (!known) {
    return (
      <Page>
        <PageHeader kicker="Route" title={route} mono />
        <EmptyState title="No such route">
          <span>
            The rules in force have no route with this path prefix.{" "}
            <Link href="/routes">All routes</Link>
          </span>
        </EmptyState>
      </Page>
    );
  }

  const t0 = moments[0]?.t ?? 0;
  const t1 = moments[moments.length - 1]?.t ?? 1;
  const points = (
    pick: (r: NonNullable<(typeof moments)[number]["routes"][string]>) => number | undefined,
  ) =>
    moments.map((m) => {
      const r = m.routes[route];
      const v = r && r.count > 0 ? pick(r) : undefined;
      return { x: m.t, y: v && v > 0 ? v : undefined };
    });
  const p99s = points((r) => r.p99_ms);
  const domain = logDomain(
    p99s.map((p) => p.y ?? 0).concat(points((r) => r.p50_ms).map((p) => p.y ?? 0)),
    100,
    2,
  );
  const events: ChartEvent[] = versionChanges(moments).map((v) => {
    const prev = versions
      .get(v.version - 1)
      ?.rules?.routes.find((r) => r.match.path_prefix === route);
    const cur = versions.get(v.version)?.rules?.routes.find((r) => r.match.path_prefix === route);
    const hedgeChange = !!prev?.hedge !== !!cur?.hedge && versions.has(v.version - 1);
    return {
      x: v.t,
      label: hedgeChange
        ? `v${v.version}: hedging ${cur?.hedge ? "on" : "off"}`
        : `rules v${v.version} applied ${clock(v.t)}`,
      tone: "ink",
    };
  });

  return (
    <Page
      inspectorLabel="Route settings"
      inspector={
        !rule ? (
          rules.loading ? (
            <Skeleton height={400} />
          ) : (
            <EmptyState title="No rule">This route is not in the rules in force.</EmptyState>
          )
        ) : (
          <>
            <InspectorHead
              kicker={`Route configuration${version !== undefined ? `, rules v${version}` : ""}`}
              title="Settings"
            />
            <div style={{ marginTop: 12 }}>
              {settingsRows(rule).map(([k, v]) => (
                <Row key={k} label={k}>
                  {v}
                </Row>
              ))}
              <Row label="Faults">
                {rule.faults?.length ? (
                  <span className={s.chips}>
                    {rule.faults.map((x, i) => (
                      <Chip key={i} tone="accent" bolt>
                        {faultText(x)} · {pct(x.probability, 0)}%
                      </Chip>
                    ))}
                  </span>
                ) : (
                  "none"
                )}
              </Row>
            </div>
            <SectionTitle>Status codes, last 60 s</SectionTitle>
            {statusBars(snap, rule.rate_limit ? policy?.limited_rps : undefined).map((b) => (
              <div key={b.label} className={s.bar}>
                <span
                  style={{
                    color: b.tone === "ink" || b.tone === "ink3" ? undefined : `var(--${b.tone})`,
                  }}
                >
                  {b.label}
                </span>
                <span className={s.barTrack} aria-hidden="true">
                  <span
                    className={s.barFill}
                    style={{
                      width: `${Math.max(b.share > 0 ? 1 : 0, b.share * 100)}%`,
                      background:
                        b.tone === "ink"
                          ? "var(--band)"
                          : b.tone === "ink3"
                            ? "var(--line-2)"
                            : `var(--${b.tone})`,
                    }}
                  />
                </span>
                <span className="tnum">{pct(b.share)}%</span>
              </div>
            ))}
            {!snap?.count && <p className={s.note}>No requests in the last minute.</p>}
            {(rule.retry || rule.hedge || policy?.retries_rps || policy?.hedges_rps) && (
              <>
                <SectionTitle>Retries and hedging</SectionTitle>
                <Row label="Retries">{rps(policy?.retries_rps ?? 0)} rps</Row>
                <Row label="Hedges won / lost / cancelled">
                  {rps(policy?.hedges_rps?.won ?? 0)} / {rps(policy?.hedges_rps?.lost ?? 0)} /{" "}
                  {rps(policy?.hedges_rps?.cancelled ?? 0)} rps
                </Row>
                {(policy?.budget_exhausted_rps?.retry || policy?.budget_exhausted_rps?.hedge) && (
                  <Row label="Refused by budget" tone="waiting">
                    {rps(
                      (policy.budget_exhausted_rps.retry ?? 0) +
                        (policy.budget_exhausted_rps.hedge ?? 0),
                    )}{" "}
                    rps
                  </Row>
                )}
                <Row label="p99 with hedging">
                  {withHedge.seconds ? msText(withHedge.p99) : "–"}
                </Row>
                <Row label="p99 without hedging">{without.seconds ? msText(without.p99) : "–"}</Row>
                <p className={s.note}>
                  {withHedge.seconds && without.seconds
                    ? `Median of per-second p99 over ${withHedge.seconds} s with and ${without.seconds} s without a hedge rule in this window.`
                    : "Both sides need traffic in this window: toggle the hedge rule in the rule editor to compare."}
                  {latest?.policy?.source !== "prometheus" && " Counters need the metrics source."}
                </p>
              </>
            )}
            <SectionTitle>Endpoints</SectionTitle>
            {endpoints.map((ep) => (
              <Row
                key={ep}
                label={
                  <span className={s.endpoint}>
                    <span
                      className={s.dot}
                      style={{
                        background:
                          upstreamHealth === "ok"
                            ? "var(--ok)"
                            : upstreamHealth === "failed"
                              ? "var(--failed)"
                              : "var(--ink-3)",
                      }}
                    />
                    <span className="mono">{ep}</span>
                  </span>
                }
              >
                {f ? `${rps(f.out / Math.max(1, endpoints.length))} rps` : "–"}
              </Row>
            ))}
            <p className={s.note}>
              The proxy does not report per-endpoint figures; the rate is split evenly.
            </p>
            <div className={s.actions}>
              <ButtonLink href={`/rules?route=${encodeURIComponent(route)}`} variant="primary">
                Edit in rules
              </ButtonLink>
              <ButtonLink href={`/captures?q=${encodeURIComponent(`route:${route}`)}`}>
                Capture this route
              </ButtonLink>
            </div>
          </>
        )
      }
    >
      <PageHeader
        kicker="Route"
        title={route}
        mono
        context={
          rule
            ? `${methodsText(rule)} to upstream ${rule.upstream} (${endpoints.length} endpoint${endpoints.length === 1 ? "" : "s"})${version !== undefined ? `, configured by rules v${version}` : ""}.`
            : "Traffic no rule matched."
        }
        side={
          <div className={s.figures}>
            <Figure label="Throughput" value={rps(snap?.rps)} unit="rps" />
            <Figure
              label="p99"
              value={ms(snap?.p99_ms).value}
              unit={ms(snap?.p99_ms).unit}
              tone="accent"
            />
            <Figure
              label="Errors"
              value={pct(errRate)}
              unit="%"
              tone={errRate > 0.05 ? "failed" : undefined}
            />
            {rule?.breaker && (
              <div className={s.breaker}>
                <BreakerChip state={f?.breaker} />
              </div>
            )}
          </div>
        }
      />
      <section aria-label="Route flow" className={s.flow}>
        {f ? (
          <RouteFlow
            route={route}
            f={f}
            rule={rule}
            breaker={f.breaker}
            endpoints={endpoints}
            version={version}
            upstreamHealth={upstreamHealth}
          />
        ) : (
          <Skeleton height={360} />
        )}
      </section>
      <div className={s.charts}>
        <section aria-labelledby="hist-title" className={s.chartCol}>
          <div className={s.chartHead}>
            <h2 id="hist-title" className={s.chartTitle}>
              Latency distribution, last 60 s
            </h2>
            <span className={s.hint}>log scale</span>
          </div>
          {snap && snap.count > 0 ? (
            <Histogram
              buckets={snap.buckets}
              p50={snap.p50_ms}
              p99={snap.p99_ms}
              faultFrom={
                delay?.ms !== undefined ? (delay.ms - (delay.jitter_ms ?? 0)) * 0.75 : undefined
              }
              faultLabel={delay ? `held ${delay.ms} ms` : undefined}
              height={250}
              bins={52}
              ariaLabel={`Latency histogram of ${route}: p50 ${msText(snap.p50_ms)}, p99 ${msText(snap.p99_ms)}`}
            />
          ) : (
            <EmptyState title="No requests in the last minute" />
          )}
        </section>
        <section aria-labelledby="pct-title" className={s.chartColWide}>
          <div className={s.chartHead}>
            <h2 id="pct-title" className={s.chartTitle}>
              p50, p95 and p99
              {moments.length > 60 ? `, last ${Math.round(moments.length / 60)} min` : ""}
            </h2>
          </div>
          {moments.length > 1 ? (
            <TimeChart
              ariaLabel={`p50, p95 and p99 of ${route} over time`}
              panels={[
                {
                  height: 200,
                  y: { kind: "log", domain },
                  series: [
                    { id: "p50", label: "p50", role: "ink3", points: points((r) => r.p50_ms) },
                    { id: "p95", label: "p95", role: "ink2", points: points((r) => r.p95_ms) },
                    { id: "p99", label: "p99", role: "focus", points: p99s },
                  ],
                },
              ]}
              x={{ domain: [t0, t1], ticks: timeTicks(t0, t1), format: hhmm }}
              events={events}
              marginRight={48}
              table={
                <table className={cs.dataTable}>
                  <thead>
                    <tr>
                      <th>Time</th>
                      <th>p50</th>
                      <th>p95</th>
                      <th>p99</th>
                    </tr>
                  </thead>
                  <tbody>
                    {moments
                      .filter((_, i) => i % 10 === 0)
                      .map((m) => (
                        <tr key={m.t}>
                          <td>{clock(m.t)}</td>
                          <td>{msText(m.routes[route]?.p50_ms)}</td>
                          <td>{msText(m.routes[route]?.p95_ms)}</td>
                          <td>{msText(m.routes[route]?.p99_ms)}</td>
                        </tr>
                      ))}
                  </tbody>
                </table>
              }
            />
          ) : (
            <Skeleton height={250} />
          )}
        </section>
      </div>
    </Page>
  );
}
