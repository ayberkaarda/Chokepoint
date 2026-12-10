"use client";

import type { BreakerState } from "@/lib/api/types";
import { msText, rps } from "@/lib/format";
import type { PipelineMoment } from "@/lib/load/shape";
import s from "./load.module.css";

export interface StationInfo {
  route?: string;
  limiter: string;
  limiterTone: "ink" | "waiting";
  breaker: string;
  breakerState?: BreakerState;
  upstream: string;
  endpoints: number;
}

const CY = 186;
const ST_TOP = 86;
const ST_BOTTOM = 286;
const STATIONS = [
  { key: "router", name: "Router", x: 290 },
  { key: "limiter", name: "Rate limiter", x: 400 },
  { key: "breaker", name: "Circuit breaker", x: 510 },
] as const;
const GRID_X = 642;
const GRID_Y = 96;
const CELL = 16;
const GAP = 5;
const GRID_PAD = 9;
const GRID_SIZE = 8 * CELL + 7 * GAP + 2 * GRID_PAD; // 181
const Q_CELL = 9;
const Q_GAP = 3;
const Q_COLS = 6;
const Q_MAX = 48;
const TARGET_X = 850;

const BREAKER_COLOR: Record<BreakerState, string> = {
  closed: "var(--ok)",
  half_open: "var(--waiting)",
  open: "var(--failed)",
};

/**
 * The chain at one second of a load run: generator → stations → in-flight
 * grid with the queue in front of it → target. Band widths follow the
 * offered (before the grid) and achieved (after it) rates.
 */
export function Pipeline({
  moment,
  maxRate,
  info,
  modelText,
}: {
  moment: PipelineMoment;
  maxRate: number;
  info: StationInfo;
  modelText: string;
}) {
  const k = 44 / Math.max(1, maxRate);
  const wIn = Math.max(3, moment.offered * k);
  const wOut = Math.max(3, moment.achieved * k);
  const perSquare = Math.max(1, moment.cap / 64);
  const busy = Math.min(64, Math.round(moment.inFlight / perSquare));
  const atCap = moment.inFlight >= moment.cap * 0.95;
  const queued = Math.min(Q_MAX, moment.late);
  const qRows = Math.max(1, Math.ceil(queued / Q_COLS));
  const qW = Q_COLS * Q_CELL + (Q_COLS - 1) * Q_GAP;
  const qX = GRID_X - 14 - qW;
  const qY = CY - (qRows * (Q_CELL + Q_GAP) - Q_GAP) / 2;
  const bandEnd = queued > 0 ? qX - 6 : GRID_X;
  const stationMetric: Record<string, { text: string; color: string }> = {
    router: { text: info.route ?? "no route", color: "var(--ink-2)" },
    limiter: {
      text: info.limiter,
      color: info.limiterTone === "waiting" ? "var(--waiting)" : "var(--ink-2)",
    },
    breaker: {
      text: info.breaker,
      color: info.breakerState ? BREAKER_COLOR[info.breakerState] : "var(--ink-2)",
    },
  };

  return (
    <svg
      viewBox="0 0 1000 300"
      className={s.pipeline}
      role="img"
      aria-label={`Load at ${rps(moment.offered)} rps offered, ${rps(moment.achieved)} rps achieved, about ${moment.inFlight} requests in flight, ${moment.late} late sends, p99 ${msText(moment.p99)}`}
    >
      {/* Band from the generator to the queue, and from the grid to the target. */}
      <line x1={160} x2={bandEnd} y1={CY} y2={CY} className={s.band} strokeWidth={wIn} />
      <line
        x1={160}
        x2={bandEnd}
        y1={CY}
        y2={CY}
        className={s.particles}
        strokeWidth={Math.min(2.5, wIn)}
      />
      <line
        x1={GRID_X + GRID_SIZE}
        x2={TARGET_X}
        y1={CY}
        y2={CY}
        className={s.band}
        strokeWidth={wOut}
      />

      {STATIONS.map((st) => (
        <g key={st.key}>
          <text x={st.x} y={46} className={s.stationName} textAnchor="middle">
            {st.name}
          </text>
          <text
            x={st.x}
            y={68}
            className={s.stationMetric}
            textAnchor="middle"
            fill={stationMetric[st.key]!.color}
          >
            {stationMetric[st.key]!.text}
          </text>
          <rect
            x={st.x - 11}
            y={ST_TOP}
            width={22}
            height={ST_BOTTOM - ST_TOP}
            rx={5}
            className={s.station}
          />
        </g>
      ))}

      {/* Generator */}
      <rect x={0.5} y={CY - 50} width={160} height={100} rx={6} className={s.box} />
      <text x={16} y={CY - 24} className={s.boxTitle}>
        Load generator
      </text>
      <text x={16} y={CY - 4} className={s.boxSub}>
        {modelText}
      </text>
      <text x={16} y={CY + 34} className={s.boxFigure}>
        {rps(moment.offered)}
        <tspan className={s.boxUnit} dx={4}>
          rps
        </tspan>
      </text>

      {/* Queue of late sends */}
      {queued > 0 && (
        <g>
          <text
            x={qX + qW / 2}
            y={qY - 10}
            textAnchor="middle"
            className={s.stationMetric}
            fill="var(--waiting)"
          >
            {moment.late} late
          </text>
          {Array.from({ length: queued }, (_, i) => (
            <rect
              key={i}
              x={qX + (i % Q_COLS) * (Q_CELL + Q_GAP)}
              y={qY + Math.floor(i / Q_COLS) * (Q_CELL + Q_GAP)}
              width={Q_CELL}
              height={Q_CELL}
              rx={1.5}
              fill="var(--waiting)"
            />
          ))}
        </g>
      )}

      {/* In-flight grid */}
      <text x={GRID_X + GRID_SIZE / 2} y={46} className={s.stationName} textAnchor="middle">
        In flight
      </text>
      <text
        x={GRID_X + GRID_SIZE / 2}
        y={68}
        className={s.stationMetric}
        textAnchor="middle"
        fill={atCap ? "var(--failed)" : "var(--ink-2)"}
      >
        ≈ {moment.inFlight} of {moment.cap}
      </text>
      <rect
        x={GRID_X}
        y={GRID_Y}
        width={GRID_SIZE}
        height={GRID_SIZE}
        rx={6}
        className={atCap ? s.gridBoxFull : s.gridBox}
      />
      {Array.from({ length: 64 }, (_, i) => {
        const col = i % 8;
        const row = Math.floor(i / 8);
        return (
          <rect
            key={i}
            x={GRID_X + GRID_PAD + col * (CELL + GAP)}
            y={GRID_Y + GRID_PAD + row * (CELL + GAP)}
            width={CELL}
            height={CELL}
            rx={2}
            className={i < busy ? s.cellBusy : s.cellIdle}
          />
        );
      })}

      {/* Target */}
      <rect
        x={TARGET_X + 0.5}
        y={CY - 50}
        width={149}
        height={100}
        rx={6}
        className={moment.overSlo ? s.boxFailed : s.box}
      />
      <text x={TARGET_X + 16} y={CY - 22} className={s.boxMono}>
        {info.upstream}
      </text>
      <text x={TARGET_X + 16} y={CY - 2} className={s.boxSub}>
        {info.endpoints} endpoint{info.endpoints === 1 ? "" : "s"}, {rps(moment.achieved)} rps
      </text>
      <text
        x={TARGET_X + 16}
        y={CY + 32}
        className={s.targetFigure}
        fill={moment.overSlo ? "var(--failed)" : "var(--ink)"}
      >
        p99 {msText(moment.p99)}
      </text>
    </svg>
  );
}
