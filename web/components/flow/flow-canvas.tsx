"use client";

import type { KeyboardEvent } from "react";
import { usePrefersReducedMotion } from "@/components/charts/use-width";
import {
  BAND_START,
  STAGES,
  SINK_W,
  UPSTREAM_W,
  UPSTREAM_X,
  type FlowModel,
  type StageId,
} from "@/lib/flow/model";
import { rps } from "@/lib/format";
import s from "./flow.module.css";

export interface Selection {
  stage: StageId;
  route?: string;
}

function stationMetric(model: FlowModel, id: StageId): { text: string; tone: string } {
  const sum = (fn: (l: FlowModel["lanes"][number]) => number) =>
    model.lanes.reduce((a, l) => a + fn(l), 0);
  switch (id) {
    case "router":
      return { text: `${rps(model.totals.in)} rps in`, tone: "var(--ink-2)" };
    case "limiter": {
      const v = sum((l) => l.limited);
      return v >= 0.05
        ? { text: `${rps(v)} rps → 429`, tone: "var(--waiting)" }
        : { text: "nothing limited", tone: "var(--ink-3)" };
    }
    case "breaker": {
      const open = model.lanes.filter((l) => l.breaker === "open").length;
      const half = model.lanes.filter((l) => l.breaker === "half_open").length;
      if (open) return { text: `${open} open, shedding`, tone: "var(--failed)" };
      if (half) return { text: `${half} half-open, probing`, tone: "var(--waiting)" };
      return { text: "all closed", tone: "var(--ok)" };
    }
    case "faults": {
      const v = sum((l) => l.held + l.injected + l.dropped);
      return v >= 0.05
        ? { text: `${rps(v)} rps altered`, tone: "var(--accent)" }
        : { text: "no faults", tone: "var(--ink-3)" };
    }
    case "upstream":
      return { text: `${rps(model.totals.out)} rps out`, tone: "var(--ink-2)" };
  }
}

function truncate(s: string, n: number) {
  return s.length > n ? s.slice(0, n - 1) + "…" : s;
}

export function FlowCanvas({
  model,
  selection,
  onSelect,
}: {
  model: FlowModel;
  selection: Selection;
  onSelect: (sel: Selection) => void;
}) {
  const reduced = usePrefersReducedMotion();
  const H = model.height;
  const stationTop = 96;
  const key = (fn: () => void) => (e: KeyboardEvent) => {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      fn();
    }
  };

  return (
    <svg
      viewBox={`0 0 1000 ${H}`}
      className={s.canvas}
      role="group"
      aria-label="Request chain: routes flow through the stages; width is the request rate"
    >
      {/* Stations */}
      {STAGES.filter((st) => st.id !== "upstream").map((st) => {
        const selected = selection.stage === st.id;
        const metric = stationMetric(model, st.id);
        return (
          <g
            key={st.id}
            role="button"
            tabIndex={0}
            aria-pressed={selected}
            aria-label={`${st.name}: ${metric.text}`}
            className={s.station}
            onClick={() => onSelect({ stage: st.id, route: selection.route })}
            onKeyDown={key(() => onSelect({ stage: st.id, route: selection.route }))}
          >
            <rect
              x={st.x - 60}
              y={30}
              width={120}
              height={model.stationBottom - 30}
              fill="transparent"
            />
            <text x={st.x} y={50} className={s.stationName}>
              {st.name}
            </text>
            <text x={st.x} y={72} className={s.stationMetric} fill={metric.tone}>
              {metric.text}
            </text>
            <rect
              x={st.x - 11}
              y={stationTop}
              width={22}
              height={model.stationBottom - stationTop}
              rx={5}
              className={selected ? `${s.stationRect} ${s.stationSelected}` : s.stationRect}
            />
          </g>
        );
      })}
      {(() => {
        const st = STAGES.find((x) => x.id === "upstream")!;
        const selected = selection.stage === "upstream";
        const metric = stationMetric(model, "upstream");
        return (
          <g
            role="button"
            tabIndex={0}
            aria-pressed={selected}
            aria-label={`Upstream pools: ${metric.text}`}
            className={s.station}
            onClick={() => onSelect({ stage: "upstream", route: selection.route })}
            onKeyDown={key(() => onSelect({ stage: "upstream", route: selection.route }))}
          >
            <text
              x={st.x}
              y={50}
              className={s.stationName}
              textDecoration={selected ? "underline" : undefined}
              fill={selected ? "var(--accent)" : undefined}
            >
              {st.name}
            </text>
            <text x={st.x} y={72} className={s.stationMetric} fill={metric.tone}>
              {metric.text}
            </text>
          </g>
        );
      })()}

      {/* Drains first, under the bands */}
      {model.drains.map((d) => (
        <path
          key={`${d.route}-${d.stage}`}
          d={d.path}
          fill="none"
          stroke={d.tone === "waiting" ? "var(--waiting)" : "var(--failed)"}
          strokeWidth={d.width}
          className={s.drain}
        />
      ))}

      {/* Lanes */}
      {model.lanes.map((l) => {
        const x = STAGES.map((st) => st.x);
        const [, xl, xb, xf] = x as [number, number, number, number, number];
        const top = l.y - l.w[0] / 2;
        const selected = selection.route === l.route;
        const segs: [number, number, number][] = [
          [BAND_START, xl, l.w[0]],
          [xl, xb, l.w[1]],
        ];
        if (!l.open) {
          segs.push([xb, xf, l.w[2]]);
          segs.push([xf, UPSTREAM_X, l.w[3]]);
        }
        const end = l.open ? xb : UPSTREAM_X;
        const sideY = top - 44;
        const hw = l.heldW;
        return (
          <g key={l.route}>
            <g
              role="button"
              tabIndex={0}
              aria-pressed={selected}
              aria-label={`Route ${l.route}, ${rps(l.in)} requests per second`}
              className={s.lane}
              onClick={() => onSelect({ stage: selection.stage, route: l.route })}
              onKeyDown={key(() => onSelect({ stage: selection.stage, route: l.route }))}
            >
              <text
                x={0}
                y={l.y - 3}
                className={selected ? `${s.routeName} ${s.routeSelected}` : s.routeName}
              >
                {truncate(l.route, 11)}
              </text>
              <text x={0} y={l.y + 16} className={s.routeRate}>
                {rps(l.in)} rps
              </text>
              {segs.map(([a, b, w], i) =>
                w > 0 ? (
                  <line
                    key={i}
                    x1={a}
                    x2={b}
                    y1={l.y}
                    y2={l.y}
                    stroke="var(--band)"
                    strokeWidth={w}
                    className={s.band}
                  />
                ) : null,
              )}
              {!reduced && (
                <line x1={BAND_START} x2={end} y1={l.y} y2={l.y} className={s.particles} />
              )}
            </g>
            {hw > 0 && (
              <g aria-hidden="true">
                <path
                  d={`M${xf - 64} ${top} C${xf - 44} ${top}, ${xf - 44} ${sideY}, ${xf - 24} ${sideY} L${xf + 24} ${sideY} C${xf + 44} ${sideY}, ${xf + 44} ${top}, ${xf + 64} ${top}`}
                  fill="none"
                  stroke="var(--accent)"
                  strokeWidth={hw}
                  className={s.drain}
                />
                <rect
                  x={xf - 45}
                  y={sideY - 16}
                  width={90}
                  height={32}
                  rx={6}
                  className={s.holdBox}
                />
                <text x={xf} y={sideY + 5} className={s.holdText}>
                  hold {l.delayMs ?? "?"} ms
                </text>
              </g>
            )}
            {l.open && (
              <g aria-hidden="true">
                <rect
                  x={xb - 7}
                  y={l.y - 20}
                  width={14}
                  height={40}
                  rx={3}
                  fill="var(--failed)"
                  className={s.wall}
                />
                <line
                  x1={xb + 8}
                  x2={UPSTREAM_X}
                  y1={l.y}
                  y2={l.y}
                  stroke="var(--ink-3)"
                  strokeWidth={1.5}
                  strokeDasharray="2 5"
                />
                <text x={(xb + UPSTREAM_X) / 2} y={l.y - 10} className={s.probeText}>
                  probes{l.rule?.breaker ? ` every ${l.rule.breaker.open_for}` : ""}
                </text>
              </g>
            )}
          </g>
        );
      })}

      {/* Upstream boxes */}
      {model.upstreams.map((u) => (
        <g key={u.name}>
          <rect
            x={UPSTREAM_X}
            y={u.y - 26}
            width={UPSTREAM_W}
            height={52}
            rx={6}
            fill="var(--panel)"
            stroke={u.health === "failed" ? "var(--failed)" : "var(--line-2)"}
          />
          <circle
            cx={UPSTREAM_X + 16}
            cy={u.y - 7}
            r={4}
            fill={
              u.health === "ok"
                ? "var(--ok)"
                : u.health === "failed"
                  ? "var(--failed)"
                  : "var(--ink-3)"
            }
          />
          <text x={UPSTREAM_X + 28} y={u.y - 2} className={s.upName}>
            {truncate(u.name, 15)}
          </text>
          <text x={UPSTREAM_X + 14} y={u.y + 17} className={s.upLine}>
            {u.line}
          </text>
        </g>
      ))}

      {/* Sinks */}
      {model.lanes.length > 0 && (
        <g>
          <text x={0} y={model.sinkY + 8} className={s.stoppedTitle}>
            Stopped in the chain
          </text>
          <text x={0} y={model.sinkY + 28} className={s.stoppedLine}>
            {rps(model.totals.stopped)} rps
            {model.totals.in > 0
              ? `, ${Math.round((model.totals.stopped / model.totals.in) * 100)}% of traffic`
              : ""}
          </text>
        </g>
      )}
      {model.sinks.map((k) => (
        <g key={k.stage}>
          <rect
            x={k.x - SINK_W / 2}
            y={model.sinkY - 4}
            width={SINK_W}
            height={8}
            rx={4}
            fill={k.tone === "waiting" ? "var(--waiting)" : "var(--failed)"}
          />
          <text x={k.x} y={model.sinkY + 32} className={s.sinkFigure}>
            {rps(k.rps)} rps
          </text>
          <text x={k.x} y={model.sinkY + 52} className={s.sinkLabel}>
            {k.label}
          </text>
        </g>
      ))}
    </svg>
  );
}
