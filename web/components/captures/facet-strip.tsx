"use client";

import type { KeyboardEvent } from "react";
import type { Facets } from "@/lib/captures/stream";
import { SLOW_MS } from "@/lib/captures/stream";
import { count } from "@/lib/format";
import s from "./captures.module.css";

interface Station {
  name: string;
  x: number;
  term?: string;
  figure: { text: string; color: string }[];
  title: string;
}

/**
 * One band through the chain with what the listed captures show at each
 * stage. Limiter and breaker refusals are never captured, so those stations
 * say so instead of showing a count. Clicking a station adds its term.
 */
export function FacetStrip({ f, onAdd }: { f: Facets; onAdd: (term: string) => void }) {
  const stations: Station[] = [
    {
      name: "Router",
      x: 150,
      figure: [{ text: `${count(f.matched)} matched`, color: "var(--ink)" }],
      title: "Captures listed",
    },
    {
      name: "Rate limiter",
      x: 320,
      figure: [{ text: "not captured", color: "var(--ink-3)" }],
      title: "Requests refused with 429 by the limiter are counted in the statistics, not captured",
    },
    {
      name: "Circuit breaker",
      x: 490,
      figure: [{ text: "not captured", color: "var(--ink-3)" }],
      title: "Requests shed by an open breaker are counted in the statistics, not captured",
    },
    {
      name: "Fault injector",
      x: 660,
      term: "status:444",
      figure: [
        {
          text: `${count(f.dropped)} dropped`,
          color: f.dropped ? "var(--accent)" : "var(--ink-3)",
        },
      ],
      title: "Add status:444 (connections dropped by a fault)",
    },
    {
      name: "Upstreams",
      x: 850,
      term: "status:>=500",
      figure: [
        { text: `${count(f.slow)} slow`, color: f.slow ? "var(--ink-2)" : "var(--ink-3)" },
        { text: ", ", color: "var(--ink-3)" },
        { text: `${count(f.failed)} failed`, color: f.failed ? "var(--failed)" : "var(--ink-3)" },
      ],
      title: `Add status:>=500 (slow means over ${SLOW_MS} ms)`,
    },
  ];

  const key = (e: KeyboardEvent, term?: string) => {
    if (term && (e.key === "Enter" || e.key === " ")) {
      e.preventDefault();
      onAdd(term);
    }
  };

  return (
    <div className={s.facet}>
      <svg
        viewBox="0 0 1000 140"
        role="group"
        aria-label="Where the listed captures were stopped or altered"
      >
        <rect x={60} y={58} width={880} height={22} fill="var(--band)" />
        {stations.map((st) => (
          <g
            key={st.name}
            className={s.station}
            role="button"
            tabIndex={st.term ? 0 : -1}
            aria-disabled={st.term ? undefined : true}
            aria-label={`${st.name}: ${st.figure.map((x) => x.text).join("")}${st.term ? `. Add ${st.term} to the filter` : ""}`}
            onClick={() => st.term && onAdd(st.term)}
            onKeyDown={(e) => key(e, st.term)}
          >
            <title>{st.title}</title>
            <text x={st.x} y={16} className={s.stationName}>
              {st.name}
            </text>
            <rect
              className={s.stationRect}
              x={st.x - 11}
              y={34}
              width={22}
              height={70}
              rx={5}
              fill="var(--raised)"
              stroke="var(--line-2)"
            />
            <text x={st.x} y={130} className={s.stationFigure}>
              {st.figure.map((part, i) => (
                <tspan key={i} fill={part.color}>
                  {part.text}
                </tspan>
              ))}
            </text>
          </g>
        ))}
      </svg>
    </div>
  );
}
