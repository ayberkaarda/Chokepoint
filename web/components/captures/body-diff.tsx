"use client";

import type { ReactNode } from "react";
import { Chip } from "@/components/ui/ui";
import type { CaptureDetail, ResponseDiff } from "@/lib/api/types";
import {
  alignLines,
  changeCounts,
  markLines,
  parseJson,
  prettyLines,
  type DiffRow,
} from "@/lib/captures/jsonlines";
import { bytes, statusTone } from "@/lib/format";
import s from "./replay.module.css";

interface Side {
  title: string;
  note?: string;
  c: CaptureDetail;
}

function PaneHead({ side }: { side: Side }) {
  const tone = statusTone(side.c.status);
  return (
    <div className={s.paneHead}>
      <span className={s.paneTitle}>
        {side.title}
        {side.note && <span className={s.paneNote}>{side.note}</span>}
      </span>
      <span
        className={s.paneStatus}
        style={{ color: tone === "ink" ? "var(--ink)" : `var(--${tone})` }}
      >
        {side.c.status}
      </span>
    </div>
  );
}

// JSON tones: keys --ink-2, numbers and literals --accent, strings --ink.
const TOKEN = /("(?:[^"\\]|\\.)*")(\s*:)?|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|true|false|null)/g;

export function JsonText({ text }: { text: string }) {
  const out: ReactNode[] = [];
  let last = 0;
  let k = 0;
  for (const m of text.matchAll(TOKEN)) {
    const i = m.index ?? 0;
    if (i > last) out.push(text.slice(last, i));
    if (m[1] !== undefined) {
      out.push(
        <span key={k++} style={{ color: m[2] ? "var(--ink-2)" : "var(--ink)" }}>
          {m[1]}
        </span>,
      );
      if (m[2]) out.push(m[2]);
    } else {
      out.push(
        <span key={k++} style={{ color: "var(--accent)" }}>
          {m[3]}
        </span>,
      );
    }
    last = i + m[0].length;
  }
  if (last < text.length) out.push(text.slice(last));
  return <>{out}</>;
}

type Cell = {
  no?: number;
  text: string;
  tone?: "removed" | "added";
  gap?: boolean;
  skip?: boolean;
};

function Pane({
  side,
  cells,
  label,
  json,
}: {
  side: Side;
  cells: Cell[];
  label: string;
  json?: boolean;
}) {
  return (
    <section className={s.pane} aria-label={label}>
      <PaneHead side={side} />
      <pre className={s.code} tabIndex={0}>
        {cells.map((c, i) => (
          <div
            key={i}
            className={[
              s.line,
              c.tone === "removed" && s.removed,
              c.tone === "added" && s.added,
              c.gap && s.gap,
            ]
              .filter(Boolean)
              .join(" ")}
          >
            <span className={s.no}>{c.no ?? ""}</span>
            <span className={c.skip ? s.skip : undefined}>
              {c.tone === "removed" && <span className="sr-only">removed: </span>}
              {c.tone === "added" && <span className="sr-only">added: </span>}
              {json && !c.skip ? <JsonText text={c.text} /> : c.text}
            </span>
          </div>
        ))}
      </pre>
    </section>
  );
}

function jsonCells(rows: DiffRow[]): [Cell[], Cell[]] {
  const left: Cell[] = [];
  const right: Cell[] = [];
  for (const r of rows) {
    left.push(
      r.left ? { no: r.left.no, text: r.left.text, tone: r.left.tone } : { text: "", gap: true },
    );
    right.push(
      r.right
        ? { no: r.right.no, text: r.right.text, tone: r.right.tone }
        : { text: "", gap: true },
    );
  }
  return [left, right];
}

function textCells(diff: ResponseDiff): [Cell[], Cell[]] {
  const left: Cell[] = [];
  const right: Cell[] = [];
  let a = 0;
  let b = 0;
  for (const l of diff.body?.lines ?? []) {
    if (l.op === "skip") {
      a += l.count ?? 0;
      b += l.count ?? 0;
      const t = `… ${l.count ?? 0} unchanged lines`;
      left.push({ text: t, skip: true });
      right.push({ text: t, skip: true });
    } else if (l.op === "equal") {
      left.push({ no: ++a, text: l.text ?? "" });
      right.push({ no: ++b, text: l.text ?? "" });
    } else if (l.op === "remove") {
      left.push({ no: ++a, text: l.text ?? "", tone: "removed" });
      right.push({ text: "", gap: true });
    } else {
      left.push({ text: "", gap: true });
      right.push({ no: ++b, text: l.text ?? "", tone: "added" });
    }
  }
  return [left, right];
}

function plainCells(body: string | undefined): Cell[] {
  if (!body) return [{ text: "(no body)", skip: true }];
  const j = parseJson(body);
  const text = j.ok ? JSON.stringify(j.value, null, 2) : body;
  return text.split("\n").map((t, i) => ({ no: i + 1, text: t }));
}

/** Summary chips of a diff, for the header row. */
export function DiffChips({ diff }: { diff: ResponseDiff }) {
  const body = diff.body;
  const chips: ReactNode[] = [];
  if (diff.equal)
    chips.push(
      <Chip key="eq" tone="ok">
        identical
      </Chip>,
    );
  if (diff.status) {
    chips.push(
      <Chip key="st" tone="accent">
        status {diff.status.from} → {diff.status.to}
      </Chip>,
    );
  }
  if (body?.kind === "json" && body.changes) {
    const n = changeCounts(body.changes);
    chips.push(<Chip key="c">{n.change} changed</Chip>);
    chips.push(
      <Chip key="a" tone={n.add ? "ok" : "neutral"}>
        {n.add} added
      </Chip>,
    );
    chips.push(
      <Chip key="r" tone={n.remove ? "failed" : "neutral"}>
        {n.remove} removed
      </Chip>,
    );
  }
  if (body?.kind === "text" && body.lines) {
    const add = body.lines.filter((l) => l.op === "add").length;
    const rem = body.lines.filter((l) => l.op === "remove").length;
    chips.push(
      <Chip key="a" tone={add ? "ok" : "neutral"}>
        {add} lines added
      </Chip>,
    );
    chips.push(
      <Chip key="r" tone={rem ? "failed" : "neutral"}>
        {rem} lines removed
      </Chip>,
    );
  }
  if (diff.headers?.length)
    chips.push(
      <Chip key="h">
        {diff.headers.length === 1 ? "1 header differs" : `${diff.headers.length} headers differ`}
      </Chip>,
    );
  if (diff.body_truncated || body?.truncated)
    chips.push(
      <Chip key="t" tone="waiting">
        diff truncated
      </Chip>,
    );
  if (body?.approximate)
    chips.push(
      <Chip key="ap" tone="waiting">
        approximate
      </Chip>,
    );
  return <>{chips}</>;
}

export function diffKindText(diff: ResponseDiff): string {
  switch (diff.body?.kind) {
    case "json":
      return "JSON, compared by pointer";
    case "text":
      return "Text, line by line";
    case "binary":
      return `Binary, ${bytes(diff.body.from_size)} → ${bytes(diff.body.to_size)}`;
    default:
      return "";
  }
}

/** Side-by-side response bodies with the engine's changes marked. */
export function BodyDiff({ diff, from, to }: { diff: ResponseDiff; from: Side; to?: Side }) {
  if (!to) {
    return (
      <div className={s.panes}>
        <Pane
          side={from}
          cells={plainCells(from.c.resp_body)}
          label={`${from.title} response body`}
          json={parseJson(from.c.resp_body).ok}
        />
        <section className={s.pane} aria-label="Replay response body">
          <div className={s.paneHead}>
            <span className={s.paneTitle}>Replay</span>
          </div>
          <p className={s.emptyPane}>Loading the replayed response…</p>
        </section>
      </div>
    );
  }
  const body = diff.body;
  let cells: [Cell[], Cell[]];
  if (body?.kind === "json") {
    const a = parseJson(from.c.resp_body);
    const b = parseJson(to.c.resp_body);
    if (a.ok && b.ok) {
      const changes = body.changes ?? [];
      cells = jsonCells(
        alignLines(
          markLines(prettyLines(a.value), changes, "from"),
          markLines(prettyLines(b.value), changes, "to"),
        ),
      );
    } else {
      cells = [plainCells(from.c.resp_body), plainCells(to.c.resp_body)];
    }
  } else if (body?.kind === "text") {
    cells = textCells(diff);
  } else if (body?.kind === "binary") {
    cells = [
      [{ text: `binary body, ${bytes(body.from_size)}`, skip: true }],
      [
        {
          text: `binary body, ${bytes(body.to_size)}${body.equal ? ", identical" : ""}`,
          skip: true,
        },
      ],
    ];
  } else {
    cells = [plainCells(from.c.resp_body), plainCells(to.c.resp_body)];
  }
  return (
    <div className={s.panes}>
      <Pane
        side={from}
        cells={cells[0]}
        label={`${from.title} response body`}
        json={body?.kind !== "text" && parseJson(from.c.resp_body).ok}
      />
      <Pane
        side={to}
        cells={cells[1]}
        label={`${to.title} response body`}
        json={body?.kind !== "text" && parseJson(to.c.resp_body).ok}
      />
    </div>
  );
}

export function HeaderDiff({
  diff,
  fromTitle,
  toTitle,
  total,
}: {
  diff: ResponseDiff;
  fromTitle: string;
  toTitle: string;
  total?: number;
}) {
  const rows = diff.headers ?? [];
  if (rows.length === 0)
    return <p className="c-ink3">Response headers are the same (Date is ignored).</p>;
  return (
    <table className={s.hdrTable} aria-label="Response header differences">
      <caption className="sr-only">
        {rows.length}
        {total ? ` of ${total}` : ""} response headers differ
      </caption>
      <colgroup>
        <col style={{ width: "24%" }} />
        <col style={{ width: "38%" }} />
        <col style={{ width: "38%" }} />
      </colgroup>
      <thead>
        <tr>
          <th scope="col">Header</th>
          <th scope="col">{fromTitle}</th>
          <th scope="col">{toTitle}</th>
        </tr>
      </thead>
      <tbody>
        {rows.map((h) => (
          <tr key={h.name}>
            <td>{h.name}</td>
            <td className={h.from ? s.removed : undefined}>
              {h.from ? h.from.join(", ") : <span className="c-ink3">–</span>}
            </td>
            <td className={h.to ? s.added : undefined}>
              {h.to ? h.to.join(", ") : <span className="c-ink3">–</span>}
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}
