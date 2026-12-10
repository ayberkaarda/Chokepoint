import type { RouteEffect } from "@/lib/rules/effect";
import type { FaultRates } from "@/lib/rules/effect";
import s from "./rules.module.css";

const K_MAX = 30; // widest band, px
const BAND_X0 = 96;
const BAND_X1 = 330;
const STATION_X = 214;

function sum(r: Record<string, number>) {
  return Object.values(r).reduce((a, b) => a + b, 0);
}

function rate(v: number) {
  return v < 10 ? v.toFixed(1).replace(/\.0$/, "") : String(Math.round(v));
}

function caption(f: FaultRates | undefined): string {
  if (!f) return "no faults";
  const parts: string[] = [];
  if (f.held > 0) parts.push(`${rate(f.held)} held`);
  const codes = Object.entries(f.injected).filter(([, v]) => v > 0);
  if (codes.length)
    parts.push(`${rate(sum(f.injected))} answered ${codes.map(([c]) => c).join(", ")}`);
  else if (f.held > 0) parts.push("no injected answers");
  if (f.dropped > 0) parts.push(`${rate(f.dropped)} dropped`);
  return parts.join(", ") || "no faults";
}

function Lane({
  y,
  label,
  faults,
  rps,
  scale,
}: {
  y: number;
  label: string;
  faults: FaultRates | undefined;
  rps: number;
  scale: number;
}) {
  const w = Math.max(10, rps * scale);
  const held = faults ? Math.max(faults.held > 0 ? 2 : 0, faults.held * scale) : 0;
  const stopped = faults ? sum(faults.injected) + faults.dropped : 0;
  const drain = stopped > 0 ? Math.max(1.5, stopped * scale) : 0;
  const top = y - w / 2;
  const hump = 26;
  return (
    <g>
      <text x={0} y={y + 4} className="cond" fontSize="13" fontWeight="600" fill="var(--ink)">
        {label}
      </text>
      {drain > 0 && (
        <path
          d={`M${STATION_X + 12} ${y + w / 2} C ${STATION_X + 12} ${y + w / 2 + 18}, ${STATION_X + 30} ${y + w / 2 + 10}, ${STATION_X + 44} ${y + w / 2 + 22}`}
          fill="none"
          stroke="var(--failed)"
          strokeWidth={drain}
        />
      )}
      <line x1={BAND_X0} x2={BAND_X1} y1={y} y2={y} stroke="var(--band)" strokeWidth={w} />
      {held > 0 && (
        <path
          d={`M${STATION_X - 46} ${top} C ${STATION_X - 30} ${top}, ${STATION_X - 30} ${top - hump}, ${STATION_X - 14} ${top - hump} L ${STATION_X + 14} ${top - hump} C ${STATION_X + 30} ${top - hump}, ${STATION_X + 30} ${top}, ${STATION_X + 46} ${top}`}
          fill="none"
          stroke="var(--accent)"
          strokeWidth={held}
        />
      )}
      <rect
        x={STATION_X - 8}
        y={y - w / 2 - 12}
        width={16}
        height={w + 24}
        rx={5}
        fill="var(--raised)"
        stroke="var(--line-2)"
      />
      <text x={BAND_X1 + 12} y={y + 4} fontSize="12" fill="var(--ink-2)">
        {caption(faults)}
      </text>
    </g>
  );
}

/** Live against draft for one route: the fault siding and drain at the fault injector. */
export function EffectFlow({
  effect,
  liveVersion,
  draftVersion,
}: {
  effect: RouteEffect;
  liveVersion: number;
  draftVersion: number;
}) {
  const scale = K_MAX / Math.max(1, effect.rps);
  const desc = `Expected effect on ${effect.route}: v${liveVersion} live ${caption(effect.live)}; v${draftVersion} draft ${caption(effect.draft)}.`;
  return (
    <svg viewBox="0 0 520 176" className={s.effectSvg} role="img" aria-label={desc}>
      <Lane
        y={56}
        label={`v${liveVersion} live`}
        faults={effect.live}
        rps={effect.rps}
        scale={scale}
      />
      <Lane
        y={140}
        label={`v${draftVersion} draft`}
        faults={effect.draft}
        rps={effect.rps}
        scale={scale}
      />
    </svg>
  );
}
