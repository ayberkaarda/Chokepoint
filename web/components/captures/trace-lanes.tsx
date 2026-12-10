"use client";

import type { CaptureDetail } from "@/lib/api/types";
import { header } from "@/lib/captures/stream";
import { bytes, msText } from "@/lib/format";
import s from "./replay.module.css";

export interface LaneInput {
  label: string;
  c: CaptureDetail;
  /** The hold of a delay fault, when one fired (ms, from the route's rule). */
  heldMs?: number;
}

const STATIONS = [
  { key: "client", name: "Client", x: 70 },
  { key: "router", name: "Router", x: 210 },
  { key: "limiter", name: "Rate limiter", x: 350 },
  { key: "breaker", name: "Breaker", x: 490 },
  { key: "faults", name: "Fault injector", x: 630 },
  { key: "upstream", name: "Upstream", x: 770 },
] as const;

type Key = (typeof STATIONS)[number]["key"];

/** Which station answered: 429 is the limiter, a fault header the injector, else the upstream. */
export function answeredAt(c: CaptureDetail): Key {
  const fault = header(c.resp_header, "X-Chokepoint-Fault");
  if (c.status === 429) return "limiter";
  if (fault && !fault.startsWith("delay")) return "faults";
  if (c.status === 444) return "faults";
  return "upstream";
}

function Lane({ lane, y, otherFault }: { lane: LaneInput; y: number; otherFault: boolean }) {
  const c = lane.c;
  const fault = header(c.resp_header, "X-Chokepoint-Fault");
  const end = answeredAt(c);
  const endX = STATIONS.find((st) => st.key === end)!.x;
  const fx = 630;
  const held = fault?.startsWith("delay");
  const statusColor =
    c.status === 429
      ? "var(--waiting)"
      : c.status >= 500 || c.status === 444
        ? "var(--failed)"
        : "var(--ink)";
  return (
    <g>
      <line x1={70} x2={endX} y1={y} y2={y} stroke="var(--band)" strokeWidth={4} />
      {end === "upstream" && (
        <line x1={770} x2={872} y1={y} y2={y} stroke="var(--band)" strokeWidth={4} />
      )}
      {held && (
        <path
          d={`M${fx - 30} ${y} C${fx - 30} ${y - 62}, ${fx + 30} ${y - 62}, ${fx + 30} ${y}`}
          fill="none"
          stroke="var(--accent)"
          strokeWidth={3}
        />
      )}
      {held && (
        <text
          x={fx + 42}
          y={y - 48}
          className={s.ringLabel}
          style={{ fill: "var(--accent)", textAnchor: "start" }}
        >
          held {lane.heldMs !== undefined ? msText(lane.heldMs) : ""}
        </text>
      )}
      {!fault && otherFault && end === "upstream" && (
        <>
          <path
            d={`M${fx - 30} ${y} C${fx - 30} ${y - 40}, ${fx + 30} ${y - 40}, ${fx + 30} ${y}`}
            fill="none"
            stroke="var(--ink)"
            strokeWidth={1.5}
            strokeDasharray="3 4"
          />
        </>
      )}
      {STATIONS.filter((st) => st.x <= endX).map((st) => {
        const isEnd = st.key === end && end !== "upstream";
        return (
          <g key={st.key}>
            <circle
              cx={st.x}
              cy={y}
              r={6}
              fill="var(--bg)"
              stroke={
                isEnd ? statusColor : st.key === "faults" && fault ? "var(--accent)" : "var(--ink)"
              }
              strokeWidth={2.5}
            />
            <text
              x={st.x}
              y={y + 26}
              className={s.ringLabel}
              style={st.key === "faults" && fault ? { fill: "var(--accent)" } : undefined}
            >
              {st.key === "client"
                ? "sent"
                : st.key === "faults"
                  ? fault
                    ? held && lane.heldMs !== undefined
                      ? `+${msText(lane.heldMs)}`
                      : fault.split(";")[0]
                    : otherFault
                      ? "bypassed"
                      : "passed"
                  : st.key === end
                    ? String(c.status)
                    : "passed"}
            </text>
          </g>
        );
      })}
      <g transform={`translate(${880} ${y - 40})`}>
        <rect
          width={120}
          height={80}
          rx={6}
          fill="var(--panel)"
          stroke={c.status >= 500 ? "var(--failed)" : "var(--line-2)"}
        />
        <text x={12} y={22} className={s.boxLabel}>
          {lane.label}
        </text>
        <text x={12} y={50} className={s.boxFigure}>
          {msText(c.duration_ms)}
        </text>
        <text x={12} y={70} className={s.boxSub}>
          <tspan fill={statusColor}>{c.status}</tspan>, {bytes(c.resp_size)}
        </text>
      </g>
    </g>
  );
}

/**
 * Two trace lanes, captured and replayed (or the two compared captures),
 * through the stations of the chain. The capture records only the total
 * time and the fault header, so rings mark the stations a request passed and
 * where it was answered, not per-stage timings.
 */
export function TraceLanes({ a, b }: { a: LaneInput; b?: LaneInput }) {
  const fa = Boolean(header(a.c.resp_header, "X-Chokepoint-Fault"));
  const fb = b ? Boolean(header(b.c.resp_header, "X-Chokepoint-Fault")) : false;
  const h = b ? 300 : 190;
  return (
    <div className={s.lanes}>
      <svg
        viewBox={`0 0 1000 ${h}`}
        role="img"
        aria-label={`Trace: ${a.label} ${msText(a.c.duration_ms)}${b ? `, ${b.label} ${msText(b.c.duration_ms)}` : ""}`}
      >
        {STATIONS.map((st) => (
          <g key={st.key}>
            <text x={st.x} y={18} className={s.stName}>
              {st.name}
            </text>
            {st.key !== "client" && (
              <rect
                x={st.x - 11}
                y={34}
                width={22}
                height={h - 44}
                rx={5}
                fill="var(--raised)"
                stroke="var(--line-2)"
              />
            )}
          </g>
        ))}
        <Lane lane={a} y={118} otherFault={fb} />
        {b && <Lane lane={b} y={240} otherFault={fa} />}
      </svg>
    </div>
  );
}

/** To-scale bars of the two total times, with the held part in accent. */
export function Waterfall({ lanes }: { lanes: LaneInput[] }) {
  const max = Math.max(...lanes.map((l) => l.c.duration_ms), 0.001);
  return (
    <div className={s.waterfall} role="list" aria-label="Total time, to scale">
      {lanes.map((l) => {
        const held = l.heldMs !== undefined ? Math.min(l.heldMs, l.c.duration_ms) : 0;
        const rest = l.c.duration_ms - held;
        return (
          <div key={l.label} role="listitem" style={{ display: "contents" }}>
            <span className={s.wfLabel}>{l.label}</span>
            <span className={s.wfTrack}>
              {held > 0 && (
                <span
                  className={`${s.wfSeg} ${s.wfHeld}`}
                  style={{ width: `${(held / max) * 100}%` }}
                >
                  held {msText(held)}
                </span>
              )}
              <span className={s.wfSeg} style={{ width: `${(rest / max) * 100}%` }} />
            </span>
            <span className={s.wfValue}>{msText(l.c.duration_ms)}</span>
          </div>
        );
      })}
    </div>
  );
}
