// Side-by-side JSON diff support: pretty-prints a document line by line with
// the JSON pointer (RFC 6901) each line belongs to, marks the lines touched
// by the engine's diff changes, and aligns the two sides so that lines only
// one side has face a hatched gap on the other.

import type { JsonChange } from "@/lib/api/types";

export interface JsonLine {
  text: string;
  /** Pointer of the value the line shows ("" is the whole document). */
  path: string;
  kind: "open" | "close" | "leaf";
}

export type LineTone = "removed" | "added";

export interface SideLine extends JsonLine {
  no: number;
  tone?: LineTone;
}

export interface DiffRow {
  left?: SideLine;
  right?: SideLine;
}

const escapeToken = (k: string) => k.replace(/~/g, "~0").replace(/\//g, "~1");

/** Pretty-prints a JSON value as lines with the pointer of each. */
export function prettyLines(value: unknown, indent = 2): JsonLine[] {
  const out: JsonLine[] = [];
  const pad = (d: number) => " ".repeat(d * indent);
  const walk = (v: unknown, path: string, depth: number, prefix: string, comma: string) => {
    if (Array.isArray(v)) {
      if (v.length === 0) {
        out.push({ text: `${pad(depth)}${prefix}[]${comma}`, path, kind: "leaf" });
        return;
      }
      out.push({ text: `${pad(depth)}${prefix}[`, path, kind: "open" });
      v.forEach((item, i) =>
        walk(item, `${path}/${i}`, depth + 1, "", i < v.length - 1 ? "," : ""),
      );
      out.push({ text: `${pad(depth)}]${comma}`, path, kind: "close" });
      return;
    }
    if (v !== null && typeof v === "object") {
      const entries = Object.entries(v as Record<string, unknown>);
      if (entries.length === 0) {
        out.push({ text: `${pad(depth)}${prefix}{}${comma}`, path, kind: "leaf" });
        return;
      }
      out.push({ text: `${pad(depth)}${prefix}{`, path, kind: "open" });
      entries.forEach(([k, item], i) =>
        walk(
          item,
          `${path}/${escapeToken(k)}`,
          depth + 1,
          `${JSON.stringify(k)}: `,
          i < entries.length - 1 ? "," : "",
        ),
      );
      out.push({ text: `${pad(depth)}}${comma}`, path, kind: "close" });
      return;
    }
    out.push({ text: `${pad(depth)}${prefix}${JSON.stringify(v)}${comma}`, path, kind: "leaf" });
  };
  walk(value, "", 0, "", "");
  return out;
}

const under = (path: string, p: string) => path === p || path.startsWith(p + "/");

/** Tones for one side: "from" marks removed and changed lines, "to" added and changed ones. */
export function markLines(
  lines: JsonLine[],
  changes: JsonChange[],
  side: "from" | "to",
): SideLine[] {
  const relevant = changes.filter((c) => (side === "from" ? c.op !== "add" : c.op !== "remove"));
  return lines.map((l, i) => {
    // A container's own brackets are touched only when the change is the container itself.
    const hit = relevant.some((c) => (c.path === "" ? true : under(l.path, c.path)));
    return { ...l, no: i + 1, tone: hit ? (side === "from" ? "removed" : "added") : undefined };
  });
}

const MAX_ALIGN = 1500;

/**
 * Aligns two marked line lists on their pointers (longest common subsequence
 * of kind + pointer), so a line only one side has faces a gap.
 */
export function alignLines(left: SideLine[], right: SideLine[]): DiffRow[] {
  if (left.length > MAX_ALIGN || right.length > MAX_ALIGN) {
    const n = Math.max(left.length, right.length);
    return Array.from({ length: n }, (_, i) => ({ left: left[i], right: right[i] }));
  }
  const key = (l: SideLine) => `${l.kind}:${l.path}`;
  const n = left.length;
  const m = right.length;
  const dp = new Uint16Array((n + 1) * (m + 1));
  const at = (i: number, j: number) => i * (m + 1) + j;
  for (let i = n - 1; i >= 0; i--) {
    for (let j = m - 1; j >= 0; j--) {
      dp[at(i, j)] =
        key(left[i]!) === key(right[j]!)
          ? dp[at(i + 1, j + 1)]! + 1
          : Math.max(dp[at(i + 1, j)]!, dp[at(i, j + 1)]!);
    }
  }
  const rows: DiffRow[] = [];
  let i = 0;
  let j = 0;
  while (i < n && j < m) {
    if (key(left[i]!) === key(right[j]!)) rows.push({ left: left[i++], right: right[j++] });
    else if (dp[at(i + 1, j)]! >= dp[at(i, j + 1)]!) rows.push({ left: left[i++] });
    else rows.push({ right: right[j++] });
  }
  while (i < n) rows.push({ left: left[i++] });
  while (j < m) rows.push({ right: right[j++] });
  return rows;
}

/** Parses a body as JSON; undefined when it is not JSON. */
export function parseJson(body: string | undefined): { ok: true; value: unknown } | { ok: false } {
  if (body === undefined || body.trim() === "") return { ok: false };
  try {
    return { ok: true, value: JSON.parse(body) };
  } catch {
    return { ok: false };
  }
}

/** Counts of the engine's changes by operation. */
export function changeCounts(changes: JsonChange[] = []): {
  change: number;
  add: number;
  remove: number;
} {
  const c = { change: 0, add: 0, remove: 0 };
  for (const x of changes) c[x.op]++;
  return c;
}
