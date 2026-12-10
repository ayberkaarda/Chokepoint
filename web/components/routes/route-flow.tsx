"use client";

import { usePrefersReducedMotion } from "@/components/charts/use-width";
import s from "@/components/flow/flow.module.css";
import { bandWidth, flowScale, type LaneFigures } from "@/lib/flow/model";
import type { BreakerState, RouteRule } from "@/lib/api/types";
import { pct, rps } from "@/lib/format";

const X = { start: 120, router: 200, limiter: 340, breaker: 480, faults: 620, pool: 740, box: 822 };
const LANE_Y = 170;
const SINK_Y = 300;

function drain(x: number, y: number, x2: number, y2: number) {
  const d = y2 - y;
  return `M${x} ${y} C${x} ${y + 0.55 * d}, ${x2} ${y2 - 0.45 * d}, ${x2} ${y2}`;
}

export function RouteFlow({
  route,
  f,
  rule,
  breaker,
  endpoints,
  version,
  upstreamHealth,
}: {
  route: string;
  f: LaneFigures;
  rule?: RouteRule;
  breaker?: BreakerState;
  endpoints: string[];
  version?: number;
  upstreamHealth: "ok" | "failed" | "idle";
}) {
  const reduced = usePrefersReducedMotion();
  const k = flowScale(f.in);
  const open = breaker === "open";
  const w0 = bandWidth(f.in, k);
  const w1 = bandWidth(f.in - f.limited, k);
  const w2 = open ? 0 : bandWidth(f.in - f.limited - f.shed, k);
  const w3 = open ? 0 : bandWidth(f.out, k);
  const delay = rule?.faults?.find((x) => x.type === "delay");
  const heldW = !open && f.held > 0 && delay ? bandWidth(f.held, k) : 0;
  const top = LANE_Y - w0 / 2;
  const eps = endpoints.slice(0, 4);
  const boxY = (i: number) => LANE_Y + (i - (eps.length - 1) / 2) * 86;
  const per = eps.length ? f.out / eps.length : 0;
  const errRate = f.in > 0 ? f.errors / f.in : 0;

  const stations = [
    { x: X.router, name: "Router", metric: `${rps(f.in)} rps matched`, tone: "var(--ink-2)" },
    {
      x: X.limiter,
      name: "Rate limiter",
      metric: rule?.rate_limit ? `${pct(f.in ? f.limited / f.in : 0)}% limited` : "no limit",
      tone: rule?.rate_limit ? "var(--waiting)" : "var(--ink-3)",
    },
    {
      x: X.breaker,
      name: "Circuit breaker",
      metric: rule?.breaker
        ? `${breaker === "half_open" ? "half-open" : (breaker ?? "unknown")}, ${pct(errRate)}% errors`
        : "no breaker",
      tone: !rule?.breaker
        ? "var(--ink-3)"
        : breaker === "open"
          ? "var(--failed)"
          : breaker === "half_open"
            ? "var(--waiting)"
            : "var(--ok)",
    },
    {
      x: X.faults,
      name: "Fault injector",
      metric: rule?.faults?.length
        ? version !== undefined
          ? `rules v${version}`
          : "faults on"
        : "no faults",
      tone: rule?.faults?.length ? "var(--accent)" : "var(--ink-3)",
    },
  ];

  const drains = [
    { x: X.limiter, rps: f.limited, w: w0, tone: "var(--waiting)", label: "429 rate limited" },
    { x: X.breaker, rps: f.shed, w: w1, tone: "var(--failed)", label: "503 shed by breaker" },
    { x: X.faults, rps: f.injected + f.dropped, w: w2, tone: "var(--failed)", label: "injected" },
  ].filter((d) => d.rps >= 0.05);

  const height = drains.length ? 380 : 290;
  return (
    <svg
      viewBox={`0 0 1000 ${height}`}
      className={s.canvas}
      role="img"
      aria-label={`${route}: ${rps(f.in)} rps in, ${rps(f.limited)} limited, ${rps(f.shed)} shed, ${rps(f.held)} held by faults, ${rps(f.injected + f.dropped)} answered by faults, ${rps(f.out)} reach the upstream`}
    >
      {stations.map((st) => (
        <g key={st.name}>
          <text x={st.x} y={40} className={s.stationName}>
            {st.name}
          </text>
          <text x={st.x} y={62} className={s.stationMetric} fill={st.tone}>
            {st.metric}
          </text>
          <rect x={st.x - 11} y={92} width={22} height={158} rx={5} className={s.stationRect} />
        </g>
      ))}
      <text x={X.pool + 30} y={40} className={s.stationName}>
        {rule?.upstream ?? "upstream"} pool
      </text>
      <text x={X.pool + 30} y={62} className={s.stationMetric} fill="var(--ink-2)">
        {endpoints.length} endpoint{endpoints.length === 1 ? "" : "s"}
      </text>

      {drains.map((d) => {
        const dw = bandWidth(d.rps, k);
        return (
          <g key={d.label}>
            <path
              d={drain(d.x + 13 + dw / 2, LANE_Y + d.w / 2 - dw / 2, d.x + 40, SINK_Y)}
              fill="none"
              stroke={d.tone}
              strokeWidth={dw}
              className={s.drain}
            />
            <rect x={d.x + 40 - 60} y={SINK_Y - 4} width={120} height={8} rx={4} fill={d.tone} />
            <text x={d.x + 40} y={SINK_Y + 30} className={s.sinkFigure}>
              {rps(d.rps)} rps
            </text>
            <text x={d.x + 40} y={SINK_Y + 50} className={s.sinkLabel}>
              {d.label}
            </text>
          </g>
        );
      })}

      <text x={0} y={LANE_Y - 3} className={s.routeName}>
        {route.length > 11 ? route.slice(0, 10) + "…" : route}
      </text>
      <text x={0} y={LANE_Y + 16} className={s.routeRate}>
        {rps(f.in)} rps
      </text>
      {(
        [
          [X.start, X.limiter, w0],
          [X.limiter, X.breaker, w1],
          [X.breaker, X.faults, w2],
          [X.faults, X.pool + 20, w3],
        ] as const
      ).map(([a, b, w], i) =>
        w > 0 ? (
          <line
            key={i}
            x1={a}
            x2={b}
            y1={LANE_Y}
            y2={LANE_Y}
            stroke="var(--band)"
            strokeWidth={w}
            className={s.band}
          />
        ) : null,
      )}
      {!reduced && !open && (
        <line x1={X.start} x2={X.pool + 20} y1={LANE_Y} y2={LANE_Y} className={s.particles} />
      )}
      {open && (
        <g>
          <rect
            x={X.breaker - 7}
            y={LANE_Y - 20}
            width={14}
            height={40}
            rx={3}
            fill="var(--failed)"
            className={s.wall}
          />
          <line
            x1={X.breaker + 8}
            x2={X.pool + 20}
            y1={LANE_Y}
            y2={LANE_Y}
            stroke="var(--ink-3)"
            strokeWidth={1.5}
            strokeDasharray="2 5"
          />
        </g>
      )}
      {heldW > 0 && (
        <g>
          <path
            d={`M${X.faults - 64} ${top} C${X.faults - 44} ${top}, ${X.faults - 44} ${top - 44}, ${X.faults - 24} ${top - 44} L${X.faults + 24} ${top - 44} C${X.faults + 44} ${top - 44}, ${X.faults + 44} ${top}, ${X.faults + 64} ${top}`}
            fill="none"
            stroke="var(--accent)"
            strokeWidth={heldW}
            className={s.drain}
          />
          <rect
            x={X.faults - 45}
            y={top - 60}
            width={90}
            height={32}
            rx={6}
            className={s.holdBox}
          />
          <text x={X.faults} y={top - 39} className={s.holdText}>
            hold {delay?.ms} ms
          </text>
        </g>
      )}

      {eps.map((ep, i) => {
        const y = boxY(i);
        const w = open ? 0 : bandWidth(per, k);
        return (
          <g key={ep}>
            {w > 0 && (
              <path
                d={`M${X.pool + 20} ${LANE_Y + (i - (eps.length - 1) / 2) * (w3 / Math.max(1, eps.length))} C${X.pool + 50} ${LANE_Y}, ${X.box - 40} ${y}, ${X.box} ${y}`}
                fill="none"
                stroke="var(--band)"
                strokeWidth={w}
                className={s.band}
              />
            )}
            <rect
              x={X.box}
              y={y - 30}
              width={176}
              height={60}
              rx={6}
              fill="var(--panel)"
              stroke={upstreamHealth === "failed" ? "var(--failed)" : "var(--line-2)"}
            />
            <circle
              cx={X.box + 16}
              cy={y - 9}
              r={4}
              fill={
                upstreamHealth === "ok"
                  ? "var(--ok)"
                  : upstreamHealth === "failed"
                    ? "var(--failed)"
                    : "var(--ink-3)"
              }
            />
            <text x={X.box + 28} y={y - 4} className={s.upName}>
              {ep.length > 17 ? ep.slice(0, 16) + "…" : ep}
            </text>
            <text x={X.box + 14} y={y + 18} className={s.upLine}>
              {open ? "probes only" : `${rps(per)} rps${eps.length > 1 ? ", round robin" : ""}`}
            </text>
          </g>
        );
      })}
    </svg>
  );
}
