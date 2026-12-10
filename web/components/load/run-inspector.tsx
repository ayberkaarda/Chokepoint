"use client";

import { ExternalIcon } from "@/components/ui/icons";
import { Figure, Row, SectionTitle } from "@/components/ui/ui";
import type { CompareResponse, CompareValue, RunReport } from "@/lib/api/types";
import { ms, msText, pct, rps } from "@/lib/format";
import { runFigures, verdict } from "@/lib/load/shape";
import { around, rowIndexAt, stepRows } from "@/lib/load/steps";
import s from "./load.module.css";

const TONE: Record<string, string> = {
  failed: "var(--failed)",
  ok: "var(--ok)",
  waiting: "var(--waiting)",
  running: "var(--running)",
  neutral: "var(--ink)",
};

function arrow(v: CompareValue | undefined, fmt: (n: number) => string): string | undefined {
  if (!v || v.a === undefined || v.b === undefined) return undefined;
  return `${fmt(v.a)} → ${fmt(v.b)}`;
}

export function RunInspector({
  report,
  t,
  onPick,
  compare,
  compareError,
  previousLabel,
  previousId,
}: {
  report: RunReport;
  t: number;
  onPick: (t: number) => void;
  compare?: CompareResponse;
  compareError?: string;
  previousLabel?: string;
  previousId?: string;
}) {
  const v = verdict(report);
  const f = runFigures(report);
  const rows = stepRows(report);
  const knee = report.breaking_point?.detected ? report.breaking_point.knee?.second : undefined;
  const selected = rowIndexAt(rows, t);
  const shown = around(rows, selected >= 0 ? selected : rowIndexAt(rows, knee));
  const p99End = ms(f.p99End);
  const sloText = report.slo ? `p${report.slo.percentile}` : "p99";

  return (
    <div>
      <p className={s.verdictKicker}>Verdict</p>
      <h2 className={s.verdict} style={{ color: TONE[v.tone] }}>
        {v.title}
      </h2>
      <p className={s.verdictText}>{v.sentence}</p>

      <div className={s.figures}>
        <Figure
          label="Max sustainable"
          value={rps(f.maxSustainable)}
          unit={f.maxSustainable !== undefined ? "rps" : undefined}
        />
        <Figure label="Peak achieved" value={rps(f.peakAchieved)} unit="rps" />
        <Figure label={`${sloText} at end`} value={p99End.value} unit={p99End.unit} />
        <Figure
          label={knee !== undefined ? "Errors after break" : "Errors"}
          value={pct(knee !== undefined ? f.errorsAfterBreak : report.summary?.error_rate)}
          unit="%"
        />
      </div>

      <SectionTitle>{knee !== undefined ? "Steps around the break" : "Steps"}</SectionTitle>
      {rows.length === 0 ? (
        <p className={s.note}>No seconds with load yet.</p>
      ) : (
        <table className={s.table}>
          <caption className="sr-only">
            Offered and achieved rate, p95 and p99 latency and error rate per step; the selected
            step is marked.
          </caption>
          <thead>
            <tr>
              <th scope="col">Offered</th>
              <th scope="col">Achieved</th>
              <th scope="col">p95 ms</th>
              <th scope="col">p99 ms</th>
              <th scope="col">Errors</th>
            </tr>
          </thead>
          <tbody>
            {shown.map((row) => {
              const isSel = rows[selected]?.key === row.key;
              return (
                <tr
                  key={row.key}
                  className={isSel ? s.selectedRow : undefined}
                  aria-current={isSel ? "true" : undefined}
                >
                  <td>
                    <button
                      type="button"
                      className={s.rowButton}
                      onClick={() => onPick(row.fromT)}
                      aria-label={`Show the step at ${rps(row.offered)} rps offered`}
                    >
                      {rps(row.offered)}
                    </button>
                  </td>
                  <td>{rps(row.achieved)}</td>
                  <td>
                    {row.p95 !== undefined ? Math.round(row.p95).toLocaleString("en-US") : "–"}
                  </td>
                  <td className={row.overSlo ? s.over : undefined}>
                    {row.p99 !== undefined ? Math.round(row.p99).toLocaleString("en-US") : "–"}
                  </td>
                  <td>{pct(row.errorRate)}%</td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}

      {previousId && (
        <>
          <SectionTitle>Against {previousLabel ?? "the previous run"}</SectionTitle>
          {compareError && <p className={s.note}>{compareError}</p>}
          {compare && (
            <>
              <Row label="Max sustainable">
                {arrow(compare.breaking_point?.sustainable_rps, (n) => `${rps(n)}`) ?? "–"} rps
              </Row>
              <Row label="Breaking point">
                {arrow(compare.breaking_point?.knee_offered_rps, (n) => rps(n)) ?? "–"} rps
              </Row>
              <Row label="Peak goodput">
                {arrow(compare.breaking_point?.peak_goodput_rps, (n) => rps(n)) ?? "–"} rps
              </Row>
              <Row label="p99 over the run">
                {arrow(compare.overall.latency_p99_ms, (n) => msText(n)) ?? "–"}
              </Row>
              <Row label="Errors">
                {arrow(compare.overall.error_pct, (n) => `${n.toFixed(1)}%`) ?? "–"}
              </Row>
              {compare.notes.length > 0 && <p className={s.note}>{compare.notes.join(" ")}</p>}
            </>
          )}
          <p className={s.note}>
            <a
              className={s.link}
              href={`/api/admin/loadgen/compare.html?a=${previousId}&b=${report.id}`}
              target="_blank"
              rel="noopener noreferrer"
            >
              Open the comparison report <ExternalIcon size={14} />
            </a>
          </p>
        </>
      )}
    </div>
  );
}
