"use client";

import Link from "next/link";
import { useState } from "react";
import { Histogram } from "@/components/charts/histogram";
import { CloseIcon } from "@/components/ui/icons";
import {
  BreakerChip,
  Button,
  ButtonLink,
  Chip,
  EmptyState,
  Figure,
  InspectorHead,
  Row,
  SectionTitle,
} from "@/components/ui/ui";
import { AdminError, routeSegment, send } from "@/lib/api/client";
import type { FaultRule, RouteSnapshot, RulesVersion } from "@/lib/api/types";
import { STAGES, type FlowModel, type Lane } from "@/lib/flow/model";
import { withoutFaults } from "@/lib/flow/pause";
import { NOTE_HEADER, encodeNote, truncateNote } from "@/lib/rules/note";
import { clock, ms, msText, pct, rps } from "@/lib/format";
import type { Selection } from "./flow-canvas";
import s from "./flow.module.css";

export function faultText(f: FaultRule): string {
  if (f.type === "delay") return `delay ${f.ms} ms${f.jitter_ms ? ` ± ${f.jitter_ms}` : ""}`;
  if (f.type === "status") return String(f.code);
  return f.type;
}

function Percentiles({ snap }: { snap?: RouteSnapshot }) {
  return (
    <div className={s.pctRow}>
      {(
        [
          ["p50", snap?.p50_ms, "var(--ink)"],
          ["p95", snap?.p95_ms, "var(--ink)"],
          ["p99", snap?.p99_ms, "var(--accent)"],
        ] as const
      ).map(([label, v, color]) => (
        <div key={label} className={s.pct}>
          <span className={s.pctLabel}>{label}</span>
          <span className={s.pctValue} style={{ color }}>
            {msText(v)}
          </span>
        </div>
      ))}
    </div>
  );
}

function RouteLink({ route }: { route: string }) {
  return (
    <Link href={`/routes/${routeSegment(route)}`} className={s.routeLink}>
      {route}
    </Link>
  );
}

export function StageInspector({
  model,
  selection,
  minute,
  rules,
  at,
  onClose,
}: {
  model: FlowModel;
  selection: Selection;
  minute: Map<string, RouteSnapshot>;
  rules?: RulesVersion;
  at?: number;
  onClose: () => void;
}) {
  const stage = STAGES.find((x) => x.id === selection.stage)!;
  const lane: Lane | undefined =
    model.lanes.find((l) => l.route === selection.route) ??
    (selection.stage === "faults"
      ? model.lanes.find((l) => l.rule?.faults?.length)
      : selection.stage === "breaker"
        ? model.lanes.find((l) => l.breaker && l.breaker !== "closed")
        : undefined) ??
    model.lanes[0];

  const head = (sub?: React.ReactNode) => (
    <div className={s.inspHead}>
      <InspectorHead kicker="Selected stage" title={stage.name} sub={sub} />
      <Button
        className=""
        small
        variant="quiet"
        aria-label="Close the stage inspector"
        onClick={onClose}
      >
        <CloseIcon />
      </Button>
    </div>
  );

  if (model.lanes.length === 0) {
    return (
      <>
        {head()}
        <div style={{ marginTop: 20 }}>
          <EmptyState title="No traffic yet">
            Send requests to the proxy (port 8080) and the stages fill in within a second.
          </EmptyState>
        </div>
      </>
    );
  }

  const version = rules?.version;
  const when = at !== undefined ? ` at ${clock(at)}` : "";

  switch (selection.stage) {
    case "faults":
      return <FaultInspector lane={lane!} head={head} minute={minute} rules={rules} when={when} />;
    case "limiter":
      return (
        <>
          {head(
            <span>
              {rps(model.lanes.reduce((a, l) => a + l.limited, 0))} rps answered 429{when}
            </span>,
          )}
          <SectionTitle>Routes</SectionTitle>
          {model.lanes.map((l) => (
            <Row
              key={l.route}
              label={
                <span>
                  <RouteLink route={l.route} />{" "}
                  <span className="c-ink3">
                    {l.rule?.rate_limit
                      ? `${l.rule.rate_limit.limit} per ${l.rule.rate_limit.window}${l.rule.rate_limit.key ? `, ${l.rule.rate_limit.key}` : ""}`
                      : "no limit"}
                  </span>
                </span>
              }
              tone={l.limited >= 0.05 ? "waiting" : undefined}
            >
              {rps(l.limited)} rps
            </Row>
          ))}
          <PolicyNote source={model.policySource} />
        </>
      );
    case "breaker":
      return (
        <>
          {head(<span>Opens on the 5xx rate over a rolling 10 s window{when}</span>)}
          <SectionTitle>Routes</SectionTitle>
          {model.lanes.map((l) => (
            <Row
              key={l.route}
              label={
                <span>
                  <RouteLink route={l.route} />{" "}
                  <span className="c-ink3">
                    {l.rule?.breaker
                      ? `${pct(l.rule.breaker.error_rate, 0)}% over ${l.rule.breaker.min_requests}, open ${l.rule.breaker.open_for}`
                      : "no breaker"}
                  </span>
                </span>
              }
            >
              {l.rule?.breaker ? (
                <BreakerChip state={l.breaker} />
              ) : (
                <span className="c-ink3">–</span>
              )}
            </Row>
          ))}
          <SectionTitle>Shed by open breakers</SectionTitle>
          {model.lanes.map((l) => (
            <Row key={l.route} label={l.route} tone={l.shed >= 0.05 ? "failed" : undefined}>
              {rps(l.shed)} rps
            </Row>
          ))}
          <PolicyNote source={model.policySource} />
        </>
      );
    case "upstream":
      return (
        <>
          {head(
            <span>
              {rps(model.totals.out)} rps reach upstreams{when}
            </span>,
          )}
          <SectionTitle>Pools</SectionTitle>
          {model.upstreams.map((u) => (
            <Row
              key={u.name}
              label={
                <span>
                  <span className="mono">{u.name}</span>{" "}
                  <span className="c-ink3">{u.routes.join(", ") || "no route with traffic"}</span>
                </span>
              }
              tone={u.health === "failed" ? "failed" : undefined}
            >
              {u.rps > 0 ? `${rps(u.rps)} rps, p99 ${msText(u.p99)}` : "idle"}
            </Row>
          ))}
        </>
      );
    default:
      return (
        <>
          {head(
            <span>
              {rps(model.totals.in)} rps matched by rules
              {version !== undefined ? ` v${version}` : ""}
              {when}
            </span>,
          )}
          <SectionTitle>Routes by rate</SectionTitle>
          {model.lanes.map((l) => (
            <Row key={l.route} label={<RouteLink route={l.route} />}>
              {rps(l.in)} rps
            </Row>
          ))}
          {model.idleRoutes.length > 0 && (
            <>
              <SectionTitle>Idle routes</SectionTitle>
              <p className={s.idle}>
                {model.idleRoutes.map((r, i) => (
                  <span key={r}>
                    {i > 0 && ", "}
                    <code>{r}</code>
                  </span>
                ))}
              </p>
            </>
          )}
        </>
      );
  }
}

function PolicyNote({ source }: { source: FlowModel["policySource"] }) {
  if (source === "engine") return null;
  return (
    <p className={s.note}>
      {source === "prometheus"
        ? "Limiter refusals, faults and breaker states come from the proxy's metrics and lag about 10 s."
        : "No metrics source: limiter and fault figures are unavailable; breaker states are unknown."}
    </p>
  );
}

function FaultInspector({
  lane,
  head,
  minute,
  rules,
  when,
}: {
  lane: Lane;
  head: (sub?: React.ReactNode) => React.ReactNode;
  minute: Map<string, RouteSnapshot>;
  rules?: RulesVersion;
  when: string;
}) {
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState<{ tone: "ok" | "failed"; text: string }>();
  const faults = lane.rule?.faults ?? [];
  const snap = minute.get(lane.route);
  const altered = lane.held + lane.injected + lane.dropped;
  const passed = Math.max(0, lane.in - lane.limited - lane.shed);
  const delay = faults.find((f) => f.type === "delay");
  const version = rules?.version;

  async function pause() {
    if (!rules?.rules) return;
    const doc = withoutFaults(rules.rules, lane.route);
    if (!doc) return;
    setBusy(true);
    setMessage(undefined);
    try {
      const { data } = await send<RulesVersion>("PUT", "/rules", doc, {
        "If-Match": `"${rules.version}"`,
        [NOTE_HEADER]: encodeNote(truncateNote(`pause faults on ${lane.route}`)),
      });
      setMessage({
        tone: "ok",
        text: `Applied as v${data.version}; faults on ${lane.route} are paused.`,
      });
    } catch (e) {
      const text =
        e instanceof AdminError && e.status === 409
          ? "The rules changed meanwhile; try again on the new version."
          : e instanceof Error
            ? e.message
            : "failed";
      setMessage({ tone: "failed", text });
    } finally {
      setBusy(false);
    }
  }

  const rateOf = (f: FaultRule) =>
    f.type === "delay" ? lane.held : f.type === "status" ? lane.injected : lane.dropped;

  return (
    <>
      {head(
        <span>
          <RouteLink route={lane.route} />
          {version !== undefined ? `, from rules v${version}` : ""}
          {when}
        </span>,
      )}
      <div className={s.figPair}>
        <Figure
          label="Requests altered"
          value={rps(altered)}
          unit="rps"
          note={passed > 0 ? `${pct(altered / passed, 0)}% of ${rps(passed)} rps` : undefined}
        />
        <Figure
          label={`p99 on ${lane.route}`}
          value={ms(snap?.p99_ms).value}
          unit={ms(snap?.p99_ms).unit}
          tone="accent"
          note="last 60 s"
        />
      </div>
      <SectionTitle>Faults in this rule</SectionTitle>
      {faults.length === 0 && (
        <p className={s.idle}>No faults on this route. Add one in the rule editor.</p>
      )}
      {faults.map((f, i) => (
        <div key={i} className={s.faultRow}>
          <span>
            <Chip tone="accent" bolt>
              {faultText(f)}
            </Chip>
            <span className={s.faultProb}>p {f.probability}</span>
          </span>
          <span className="tnum">
            {rps(rateOf(f))} rps{lane.faultsEstimated ? " expected" : ""}
          </span>
        </div>
      ))}
      <SectionTitle>Latency on {lane.route}, last 60 s</SectionTitle>
      {snap && snap.count > 0 ? (
        <Histogram
          buckets={snap.buckets}
          p50={snap.p50_ms}
          p99={snap.p99_ms}
          faultFrom={
            delay?.ms !== undefined ? (delay.ms - (delay.jitter_ms ?? 0)) * 0.75 : undefined
          }
          faultLabel={delay ? `held ${delay.ms} ms` : undefined}
          ground="panel"
          height={150}
          ariaLabel={`Latency histogram of ${lane.route} over the last minute: p50 ${msText(snap.p50_ms)}, p99 ${msText(snap.p99_ms)}`}
        />
      ) : (
        <p className={s.idle}>No requests in the last minute.</p>
      )}
      <Percentiles snap={snap} />
      <SectionTitle>Stage counters</SectionTitle>
      <Row label="In">{rps(passed)} rps</Row>
      {delay && <Row label={`Held ${delay.ms} ms`}>{rps(lane.held)} rps</Row>}
      {faults
        .filter((f) => f.type === "status")
        .map((f, i) => (
          <Row key={i} label={`Answered ${f.code}`} tone="failed">
            {rps(lane.injected)} rps
          </Row>
        ))}
      {faults.some((f) => f.type === "drop") && (
        <Row label="Dropped" tone="failed">
          {rps(lane.dropped)} rps
        </Row>
      )}
      <Row label={`Passed to ${lane.upstream}`}>{rps(lane.out)} rps</Row>
      {lane.faultsEstimated && faults.length > 0 && (
        <p className={s.note}>
          No fault metrics yet: figures are expected values from the probabilities.
        </p>
      )}
      <div className={s.inspActions}>
        <ButtonLink href={`/rules?route=${encodeURIComponent(lane.route)}`} variant="primary">
          Edit rule{version !== undefined ? ` v${version}` : ""}
        </ButtonLink>
        {faults.length > 0 && (
          <Button onClick={pause} disabled={busy || !rules?.rules}>
            {busy ? "Pausing…" : faults.length === 1 ? "Pause this fault" : "Pause these faults"}
          </Button>
        )}
      </div>
      {message && (
        <p className={s.message} role="status" style={{ color: `var(--${message.tone})` }}>
          {message.text}
        </p>
      )}
    </>
  );
}
