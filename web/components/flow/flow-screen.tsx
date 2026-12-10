"use client";

import { useEffect, useMemo, useState } from "react";
import { useLive } from "@/components/live/use-live";
import { useRules } from "@/components/live/use-rules";
import { Page } from "@/components/shell/page";
import { Button, EmptyState, ErrorState, Figure, PageHeader, Skeleton } from "@/components/ui/ui";
import { getJson } from "@/lib/api/client";
import type { RouteSnapshot, VersionsResponse } from "@/lib/api/types";
import { bucketPercentile, mergeBuckets } from "@/lib/charts/scale";
import { buildFlow } from "@/lib/flow/model";
import { clock, ms, pct, rps } from "@/lib/format";
import { FlowCanvas, type Selection } from "./flow-canvas";
import s from "./flow.module.css";
import { Scrubber } from "./scrubber";
import { StageInspector } from "./stage-inspector";

/** Header figures over the last minute of every route. */
export function headerFigures(minute: RouteSnapshot[]) {
  const count = minute.reduce((a, r) => a + r.count, 0);
  const errors = minute.reduce((a, r) => a + r.errors, 0);
  const p99 = bucketPercentile(mergeBuckets(minute.map((r) => r.buckets)), 99);
  return { errorRate: count ? errors / count : 0, p99, count };
}

export function FlowScreen() {
  const live = useLive();
  const rules = useRules(live.latest?.rules_version);
  const [at, setAt] = useState<number | undefined>(undefined);
  const [selection, setSelection] = useState<Selection>({ stage: "faults" });
  const { moments, latest } = live;
  const version = latest?.rules_version;
  const [versionTimes, setVersionTimes] = useState<{ t: number; version: number }[]>([]);
  useEffect(() => {
    if (version === undefined) return;
    let alive = true;
    getJson<VersionsResponse>("/rules/versions").then(
      ({ data }) =>
        alive &&
        setVersionTimes(
          data.versions.map((v) => ({ t: Date.parse(v.created_at), version: v.version })),
        ),
      () => undefined,
    );
    return () => {
      alive = false;
    };
  }, [version]);

  const index = useMemo(() => {
    if (moments.length === 0) return -1;
    if (at === undefined) return moments.length - 1;
    let i = moments.length - 1;
    while (i > 0 && moments[i]!.t > at) i--;
    return i;
  }, [moments, at]);

  const model = useMemo(
    () =>
      index >= 0 ? buildFlow({ moments, index, rules: rules.data?.rules, latest }) : undefined,
    [moments, index, rules.data, latest],
  );
  const minute = useMemo(
    () => new Map((latest?.routes ?? []).map((r) => [r.route, r.minute])),
    [latest],
  );
  const figures = headerFigures([...minute.values()]);
  const open = model?.lanes.filter((l) => l.breaker === "open").length ?? 0;
  const focus = selection.route ?? model?.lanes.find((l) => l.rule?.faults?.length)?.route;

  const header = (
    <PageHeader
      title="Traffic flow"
      context={
        model && model.lanes.length
          ? `${rps(model.totals.in)} rps enter the chain, ${rps(model.totals.out)} rps reach upstreams, ${rps(model.totals.stopped)} rps are stopped on the way.`
          : "Every route as a band through the chain; width is its request rate."
      }
      side={
        <div className={s.headerFigures}>
          <Figure
            label="Error rate"
            value={pct(figures.errorRate)}
            unit="%"
            tone={figures.errorRate > 0.05 ? "failed" : undefined}
          />
          <Figure
            label="p99, all routes"
            value={ms(figures.p99).value}
            unit={ms(figures.p99).unit}
          />
          <Figure label="Breakers" value={`${open} open`} tone={open ? "failed" : "ok"} />
        </div>
      }
    />
  );

  if (live.status === "down" && !latest) {
    return (
      <Page>
        {header}
        <ErrorState title="The admin API does not answer">
          The dashboard server cannot reach the proxy&apos;s admin API. It retries every few
          seconds.
        </ErrorState>
      </Page>
    );
  }

  return (
    <Page
      inspectorLabel="Stage inspector"
      inspector={
        model ? (
          <StageInspector
            model={model}
            selection={selection}
            minute={minute}
            rules={rules.data}
            at={at}
            onClose={() => setSelection({ stage: "router" })}
          />
        ) : (
          <Skeleton height={420} />
        )
      }
    >
      {header}
      <section aria-label="Flow canvas" className={s.canvasWrap}>
        {at !== undefined && (
          <div className={s.replayBanner} role="status">
            Showing {clock(at)}
            <Button small onClick={() => setAt(undefined)}>
              Back to live
            </Button>
          </div>
        )}
        {!model ? (
          <Skeleton height={480} />
        ) : model.lanes.length === 0 ? (
          <div style={{ minHeight: 300, paddingTop: 40 }}>
            <EmptyState title="No traffic in the last minute">
              Routes appear as bands as soon as requests reach the proxy.
            </EmptyState>
          </div>
        ) : (
          <FlowCanvas model={model} selection={selection} onSelect={setSelection} />
        )}
        {model && model.lanes.length > 0 && <FlowTable model={model} />}
      </section>
      <section aria-labelledby="timeline-title">
        <div className={s.scrubHead}>
          <h2 id="timeline-title" className={s.scrubTitle}>
            Timeline, p99 by route
          </h2>
          <span className={s.scrubHint}>
            {`Drag the handle or use the arrow keys to replay the flow at any second${
              moments.length > 60 ? ` of the last ${Math.round(moments.length / 60)} min` : ""
            }`}
          </span>
        </div>
        <Scrubber
          moments={moments}
          routes={model?.lanes.map((l) => l.route) ?? []}
          focus={focus}
          at={at}
          onScrub={setAt}
          versionTimes={versionTimes}
        />
      </section>
    </Page>
  );
}

/** Text alternative of the canvas. */
function FlowTable({ model }: { model: NonNullable<ReturnType<typeof buildFlow>> }) {
  return (
    <table className="sr-only">
      <caption>Requests per second through each stage</caption>
      <thead>
        <tr>
          <th>Route</th>
          <th>In</th>
          <th>Rate limited</th>
          <th>Breaker</th>
          <th>Shed</th>
          <th>Held by faults</th>
          <th>Injected or dropped</th>
          <th>To upstream</th>
        </tr>
      </thead>
      <tbody>
        {model.lanes.map((l) => (
          <tr key={l.route}>
            <th scope="row">{l.route}</th>
            <td>{rps(l.in)}</td>
            <td>{rps(l.limited)}</td>
            <td>{l.breaker ?? "none"}</td>
            <td>{rps(l.shed)}</td>
            <td>{rps(l.held)}</td>
            <td>{rps(l.injected + l.dropped)}</td>
            <td>{rps(l.out)}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}
