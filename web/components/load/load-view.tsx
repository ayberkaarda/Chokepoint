"use client";

import Link from "next/link";
import { usePathname, useRouter, useSearchParams } from "next/navigation";
import { useCallback, useEffect, useMemo, useState } from "react";
import { useLive } from "@/components/live/use-live";
import { Page } from "@/components/shell/page";
import {
  Actions,
  Button,
  ButtonLink,
  Chip,
  EmptyState,
  ErrorState,
  Figure,
  PageHeader,
  Skeleton,
} from "@/components/ui/ui";
import { AdminError, getJson, send } from "@/lib/api/client";
import type {
  CompareResponse,
  RouteRule,
  RulesVersion,
  RunList,
  RunListItem,
  RunReport,
} from "@/lib/api/types";
import { clock, mmss, ms, rps } from "@/lib/format";
import { describeScenario, momentCaption, momentOf, previousRun } from "@/lib/load/shape";
import s from "./load.module.css";
import { Pipeline, type StationInfo } from "./pipeline";
import { RunChart } from "./run-chart";
import { RunInspector } from "./run-inspector";
import { startRun, StartForm } from "./start-form";

type Load<T> =
  | { state: "loading" }
  | { state: "error"; status?: number; error: string }
  | { state: "ok"; data: T };

function errorOf(e: unknown): { status?: number; error: string } {
  if (e instanceof AdminError) return { status: e.status, error: e.message };
  return { error: "The dashboard server did not answer." };
}

const STATUS_TONE = { running: "running", completed: "ok", stopped: "waiting" } as const;

function StatusChip({ status }: { status: string }) {
  const tone = STATUS_TONE[status as keyof typeof STATUS_TONE] ?? "neutral";
  return (
    <Chip tone={tone} dot>
      {status}
    </Chip>
  );
}

/** Longest segment-bounded prefix match, as the proxy's router does. */
export function matchRoute(routes: RouteRule[], path: string): RouteRule | undefined {
  const p = path.split("?")[0] ?? path;
  let best: RouteRule | undefined;
  for (const r of routes) {
    const pre = r.match.path_prefix;
    const ok = p === pre || p.startsWith(pre.endsWith("/") ? pre : pre + "/");
    if (ok && (!best || pre.length > best.match.path_prefix.length)) best = r;
  }
  return best;
}

export function LoadView() {
  const params = useSearchParams();
  const router = useRouter();
  const pathname = usePathname();
  const live = useLive();
  const runParam = params.get("run") ?? undefined;

  const [list, setList] = useState<Load<RunList>>({ state: "loading" });
  const [listRev, setListRev] = useState(0);
  const [report, setReport] = useState<Load<RunReport> | undefined>();
  const [rules, setRules] = useState<RulesVersion | undefined>();
  const [compare, setCompare] = useState<{ key: string; data?: CompareResponse; error?: string }>();
  const [picked, setPicked] = useState<{ id: string; t: number } | undefined>();
  const [formOpen, setFormOpen] = useState(false);
  const [actionError, setActionError] = useState<string | undefined>();
  const [busy, setBusy] = useState(false);

  const runs = useMemo(() => (list.state === "ok" ? list.data.runs : []), [list]);
  const selectedId = runParam ?? runs[0]?.id;
  const anyRunning = runs.some((r) => r.status === "running");

  // Runs list: on load, after actions, and every 2 s while a run is going.
  useEffect(() => {
    let alive = true;
    getJson<RunList>("/loadgen/runs").then(
      ({ data }) => alive && setList({ state: "ok", data }),
      (e) => alive && setList({ state: "error", ...errorOf(e) }),
    );
    return () => {
      alive = false;
    };
  }, [listRev]);
  useEffect(() => {
    if (!anyRunning) return;
    const id = setInterval(() => setListRev((n) => n + 1), 2000);
    return () => clearInterval(id);
  }, [anyRunning]);

  // Rules, for the stations of the pipeline.
  useEffect(() => {
    getJson<RulesVersion>("/rules").then(
      ({ data }) => setRules(data),
      () => undefined,
    );
  }, []);

  // The selected run's report; polled every second while it runs.
  const reportRunning =
    report?.state === "ok" && report.data.id === selectedId && report.data.status === "running";
  useEffect(() => {
    if (!selectedId) return;
    let alive = true;
    const load = () =>
      getJson<RunReport>(`/loadgen/runs/${selectedId}`).then(
        ({ data }) => {
          if (!alive) return;
          setReport({ state: "ok", data });
          if (data.status !== "running") setListRev((n) => n + 1);
        },
        (e) => alive && setReport({ state: "error", ...errorOf(e) }),
      );
    void load();
    const id = reportRunning ? setInterval(load, 1000) : undefined;
    return () => {
      alive = false;
      if (id) clearInterval(id);
    };
  }, [selectedId, reportRunning]);

  const current = report?.state === "ok" && report.data.id === selectedId ? report.data : undefined;
  const prev = selectedId ? previousRun(runs, selectedId) : undefined;
  const compareKey =
    current && prev && current.status !== "running" ? `${prev.id}:${current.id}` : undefined;

  useEffect(() => {
    if (!compareKey) return;
    const [a, b] = compareKey.split(":");
    getJson<CompareResponse>("/loadgen/compare", { a, b }).then(
      ({ data }) => setCompare({ key: compareKey, data }),
      (e) => setCompare({ key: compareKey, error: errorOf(e).error }),
    );
  }, [compareKey]);

  const select = useCallback(
    (id: string) => {
      router.replace(`${pathname}?run=${id}`, { scroll: false });
    },
    [router, pathname],
  );

  const onStarted = (r: RunReport) => {
    setFormOpen(false);
    setActionError(undefined);
    setReport({ state: "ok", data: r });
    setListRev((n) => n + 1);
    select(r.id);
  };

  async function runAgain(r: RunReport) {
    setBusy(true);
    setActionError(undefined);
    const { headers, ...scenario } = r.scenario;
    // Redacted credential headers cannot be sent again; others can.
    const kept = Object.fromEntries(
      Object.entries(headers ?? {}).filter(([, v]) => v !== "[REDACTED]"),
    );
    const res = await startRun({
      ...scenario,
      ...(Object.keys(kept).length ? { headers: kept } : {}),
    });
    setBusy(false);
    if (res.ok) onStarted(res.report);
    else setActionError([res.error, ...res.details].join(" "));
  }

  async function stop(id: string) {
    setBusy(true);
    try {
      const { data } = await send<RunReport>("POST", `/loadgen/runs/${id}/stop`);
      setReport({ state: "ok", data });
      setListRev((n) => n + 1);
    } catch (e) {
      setActionError(errorOf(e).error);
    } finally {
      setBusy(false);
    }
  }

  // ------------------------------------------------------------- states

  if (list.state === "loading") {
    return (
      <Page inspector={<Skeleton height={300} />} inspectorLabel="Verdict">
        <PageHeader kicker="Load runs" title="Load runs" context="Loading runs…" />
        <Skeleton height={300} />
      </Page>
    );
  }
  if (list.state === "error") {
    return (
      <Page>
        <PageHeader kicker="Load runs" title="Load runs" />
        {list.status === 404 ? (
          <ErrorState title="The load generator is off">
            This proxy answers 404 on /loadgen. It runs only with CHOKEPOINT_ADMIN_TOKEN set or
            CHOKEPOINT_LOADGEN=true (the Compose demo turns it on).
          </ErrorState>
        ) : (
          <ErrorState title="Load runs could not be read">{list.error}</ErrorState>
        )}
      </Page>
    );
  }
  if (runs.length === 0 && !current) {
    return (
      <Page>
        <PageHeader
          kicker="Load runs"
          title="Load runs"
          context="Drive open-model load through the whole chain and find where the target breaks."
        />
        <StartForm onStarted={onStarted} maxRps={list.data.limits.max_rps} />
        <EmptyState title="No load runs yet">
          Runs are kept in memory, the newest {list.data.limits.history}; start one above.
        </EmptyState>
      </Page>
    );
  }

  // ------------------------------------------------------------- run

  const liveRun = live.latest?.runs?.find((r) => r.id === selectedId);
  const running = current?.status === "running";
  const knee = current?.breaking_point?.detected ? current.breaking_point.knee?.second : undefined;
  const series = current?.series ?? [];
  const lastT = series.length ? series[series.length - 1]!.t : 0;
  // Default moment: the knee, else the last planned second (later seconds
  // carry only late answers).
  const planned = current?.progress.duration_s || lastT + 1;
  const lastPlanned = Math.min(lastT, planned - 1);
  const t =
    picked && picked.id === selectedId ? picked.t : running ? lastPlanned : (knee ?? lastPlanned);
  const moment = current ? momentOf(current, t) : undefined;
  const maxRate = Math.max(1, ...series.map((p) => Math.max(p.offered, p.achieved_rps)));

  const route =
    current && rules?.rules ? matchRoute(rules.rules.routes, current.scenario.path) : undefined;
  const upstreamName = route?.upstream ?? "target";
  const up = rules?.rules?.upstreams?.[upstreamName];
  const breakerState = route
    ? live.latest?.policy?.routes[route.match.path_prefix]?.breaker
    : undefined;
  const info: StationInfo = {
    route: route?.match.path_prefix,
    limiter: route?.rate_limit
      ? `${route.rate_limit.limit} per ${route.rate_limit.window}${route.rate_limit.key ? `, ${route.rate_limit.key}` : ""}`
      : "no limit",
    limiterTone: route?.rate_limit ? "waiting" : "ink",
    breaker: breakerState
      ? breakerState.replace("_", "-")
      : route?.breaker
        ? `opens at ${Math.round(route.breaker.error_rate * 100)}% errors`
        : "none",
    breakerState,
    upstream: upstreamName,
    endpoints: up?.endpoints?.length ?? 1,
  };

  const kicker = current
    ? running
      ? `Load run, running ${mmss(liveRun?.elapsed_s ?? current.progress.elapsed_s)} of ${mmss(current.progress.duration_s)}`
      : `Load run, ${current.status} ${current.ended ? clock(current.ended) : ""}`
    : "Load run";
  const p99Now = ms(liveRun?.latency_p99_ms ?? current?.progress.latency_p99_ms);

  const inspector =
    current && report?.state === "ok" ? (
      <RunInspector
        report={current}
        t={t}
        onPick={(nt) => setPicked({ id: current.id, t: nt })}
        previousId={prev?.id}
        previousLabel={prev ? `the run of ${clock(prev.started ?? prev.created)}` : undefined}
        compare={compare?.key === compareKey ? compare?.data : undefined}
        compareError={compare?.key === compareKey ? compare?.error : undefined}
      />
    ) : report?.state === "error" ? (
      <ErrorState title="Run report unavailable">{report.error}</ErrorState>
    ) : (
      <Skeleton height={300} />
    );

  return (
    <Page inspector={inspector} inspectorLabel="Verdict">
      <PageHeader
        kicker={kicker}
        title={current?.name || current?.id || "Load run"}
        context={current ? describeScenario(current.scenario) : "Loading the run…"}
        side={
          <Actions>
            {running && (
              <>
                <Figure
                  label="Offered"
                  value={rps(liveRun?.offered_rps ?? current?.progress.offered_rps)}
                  unit="rps"
                />
                <Figure
                  label="Achieved"
                  value={rps(liveRun?.achieved_rps ?? current?.progress.achieved_rps)}
                  unit="rps"
                />
                <Figure label="p99" value={p99Now.value} unit={p99Now.unit} />
              </>
            )}
            <Button onClick={() => setFormOpen((o) => !o)} aria-expanded={formOpen}>
              New run
            </Button>
            {current && !running && prev && (
              <ButtonLink
                href={`/api/admin/loadgen/compare.html?a=${prev.id}&b=${current.id}`}
                external
              >
                Compare with previous
              </ButtonLink>
            )}
            {current && !running && (
              <ButtonLink
                href={`/api/admin/loadgen/runs/${current.id}/report.html?download=1`}
                download
              >
                Export report
              </ButtonLink>
            )}
            {current && running && (
              <Button variant="primary" onClick={() => void stop(current.id)} disabled={busy}>
                Stop run
              </Button>
            )}
            {current && !running && (
              <Button
                variant="primary"
                onClick={() => void runAgain(current)}
                disabled={busy || anyRunning}
              >
                Run again
              </Button>
            )}
          </Actions>
        }
      />
      {actionError && (
        <div className={s.problems} role="alert" style={{ marginBottom: 16 }}>
          {actionError}
        </div>
      )}
      {formOpen && (
        <StartForm
          onStarted={onStarted}
          onClose={() => setFormOpen(false)}
          maxRps={list.data.limits.max_rps}
        />
      )}

      {current && moment ? (
        <>
          <Pipeline
            moment={moment}
            maxRate={maxRate}
            info={info}
            modelText={`${current.scenario.stages[0]?.model ?? "open"} model, in-process`}
          />
          <p className={s.caption} aria-live="polite">
            {momentCaption(moment)}
            <span className={s.captionNote}>
              In flight is estimated from sends per second × median service time; the API has no
              pool occupancy.
            </span>
          </p>
          <hr className={s.divider} />
          <div className={s.chartHead}>
            <h2 className={s.chartTitle}>
              Run timeline, {mmss(current.progress.duration_s || lastT + 1)}
            </h2>
            <span className={s.chartAside}>
              The handle sets the moment drawn above: {mmss(moment.t)}
              {knee !== undefined && moment.t === knee ? ", the breaking point" : ""}
            </span>
          </div>
          <RunChart
            report={current}
            t={t}
            onChange={(nt) => setPicked({ id: current.id, t: nt })}
          />
        </>
      ) : current ? (
        <EmptyState title="Waiting for the first second">
          The first complete second arrives shortly.
        </EmptyState>
      ) : (
        <Skeleton height={300} />
      )}

      <hr className={s.divider} />
      <RunsTable runs={runs} selectedId={selectedId} />
    </Page>
  );
}

function RunsTable({ runs, selectedId }: { runs: RunListItem[]; selectedId?: string }) {
  return (
    <section aria-labelledby="runs-title">
      <h2 className={s.chartTitle} id="runs-title" style={{ marginBottom: 8 }}>
        Recent runs
      </h2>
      <table className={`${s.table} ${s.runs}`}>
        <thead>
          <tr>
            <th scope="col">Started</th>
            <th scope="col">Name</th>
            <th scope="col">Path</th>
            <th scope="col">Status</th>
            <th scope="col">Duration</th>
            <th scope="col">Last second</th>
          </tr>
        </thead>
        <tbody>
          {runs.map((r) => {
            const sel = r.id === selectedId;
            return (
              <tr key={r.id} className={sel ? s.selectedRow : undefined}>
                <td className="mono">{clock(r.started ?? r.created)}</td>
                <td>
                  <Link
                    href={`/load?run=${r.id}`}
                    className={s.runsName}
                    aria-current={sel ? "page" : undefined}
                  >
                    {r.name || r.id}
                  </Link>
                </td>
                <td className="mono">{r.path}</td>
                <td>
                  <StatusChip status={r.status} />
                  {r.status === "running" && (
                    <span className={s.muted}>
                      {" "}
                      {mmss(r.elapsed_s)} of {mmss(r.duration_s)}
                    </span>
                  )}
                </td>
                <td className="tnum">{mmss(r.duration_s)}</td>
                <td className="tnum">
                  {r.status === "running"
                    ? `${rps(r.offered_rps)} → ${rps(r.achieved_rps)} rps, p99 ${ms(r.latency_p99_ms).value} ${ms(r.latency_p99_ms).unit}`
                    : "–"}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </section>
  );
}
