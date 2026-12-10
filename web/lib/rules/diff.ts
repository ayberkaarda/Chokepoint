// Unified line diff of two rules documents, with hunk headers that name the
// route and the section a change is in ("@@ /orders, faults @@").

export type DiffOp = "equal" | "add" | "remove";

export interface DiffLine {
  op: DiffOp;
  text: string;
  /** 1-based line in the old text (equal and remove). */
  oldLine?: number;
  /** 1-based line in the new text (equal and add). */
  newLine?: number;
}

export interface Hunk {
  header: string;
  route?: string;
  section?: string;
  lines: DiffLine[];
}

export interface UnifiedDiff {
  hunks: Hunk[];
  added: number;
  removed: number;
  /** New-text lines that were added or changed, for editor decorations. */
  changedLines: number[];
  /** Routes the changes fall in. */
  routes: string[];
}

export function splitLines(text: string): string[] {
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  if (lines.length > 1 && lines[lines.length - 1] === "") lines.pop();
  return lines;
}

/** Line diff by longest common subsequence, after trimming the common ends. */
export function lineDiff(a: string[], b: string[]): DiffLine[] {
  let pre = 0;
  while (pre < a.length && pre < b.length && a[pre] === b[pre]) pre++;
  let suf = 0;
  while (
    suf < a.length - pre &&
    suf < b.length - pre &&
    a[a.length - 1 - suf] === b[b.length - 1 - suf]
  )
    suf++;
  const am = a.slice(pre, a.length - suf);
  const bm = b.slice(pre, b.length - suf);
  const n = am.length;
  const m = bm.length;
  const out: DiffLine[] = [];
  for (let i = 0; i < pre; i++)
    out.push({ op: "equal", text: a[i]!, oldLine: i + 1, newLine: i + 1 });

  if (n * m > 4_000_000) {
    // Too large to compare line by line: replace the middle as a whole.
    am.forEach((t, i) => out.push({ op: "remove", text: t, oldLine: pre + i + 1 }));
    bm.forEach((t, j) => out.push({ op: "add", text: t, newLine: pre + j + 1 }));
  } else {
    // lcs[i][j] = LCS length of am[i:] and bm[j:]
    const lcs: Uint32Array[] = Array.from({ length: n + 1 }, () => new Uint32Array(m + 1));
    for (let i = n - 1; i >= 0; i--) {
      for (let j = m - 1; j >= 0; j--) {
        lcs[i]![j] =
          am[i] === bm[j] ? lcs[i + 1]![j + 1]! + 1 : Math.max(lcs[i + 1]![j]!, lcs[i]![j + 1]!);
      }
    }
    let i = 0;
    let j = 0;
    while (i < n || j < m) {
      if (i < n && j < m && am[i] === bm[j]) {
        out.push({ op: "equal", text: am[i]!, oldLine: pre + i + 1, newLine: pre + j + 1 });
        i++;
        j++;
      } else if (j < m && (i >= n || lcs[i]![j + 1]! >= lcs[i + 1]![j]!)) {
        out.push({ op: "add", text: bm[j]!, newLine: pre + j + 1 });
        j++;
      } else {
        out.push({ op: "remove", text: am[i]!, oldLine: pre + i + 1 });
        i++;
      }
    }
    // Show removals before additions inside each changed run.
    reorderRuns(out, pre);
  }
  for (let k = 0; k < suf; k++) {
    const oi = a.length - suf + k;
    const ni = b.length - suf + k;
    out.push({ op: "equal", text: a[oi]!, oldLine: oi + 1, newLine: ni + 1 });
  }
  return out;
}

function reorderRuns(lines: DiffLine[], from: number) {
  let k = from;
  while (k < lines.length) {
    if (lines[k]!.op === "equal") {
      k++;
      continue;
    }
    let e = k;
    while (e < lines.length && lines[e]!.op !== "equal") e++;
    const run = lines.slice(k, e);
    const sorted = [...run.filter((l) => l.op === "remove"), ...run.filter((l) => l.op === "add")];
    lines.splice(k, run.length, ...sorted);
    k = e;
  }
}

const KEY = /^(\s*)(?:-\s+)?"?([A-Za-z_][\w-]*)"?\s*:/;
const PREFIX = /path_prefix"?\s*:\s*"?([^",\s}\]]+)/;

function indentOf(line: string): number {
  return line.length - line.trimStart().length;
}

/** The route and section a line belongs to, from the text's structure. */
export function contextOf(
  lines: string[],
  index: number,
): { route?: string; section?: string; top?: string } {
  let level = indentOf(lines[index] ?? "");
  const own = KEY.exec(lines[index] ?? "");
  const chain: { indent: number; key?: string; item: boolean; line: number }[] = [
    {
      indent: level,
      key: own?.[2],
      item: /^\s*-\s/.test(lines[index] ?? "") || /^\s*\{/.test(lines[index] ?? ""),
      line: index,
    },
  ];
  for (let i = index - 1; i >= 0 && level > 0; i--) {
    const l = lines[i]!;
    if (!l.trim() || l.trim().startsWith("#")) continue;
    const ind = indentOf(l);
    if (ind >= level) continue;
    level = ind;
    const m = KEY.exec(l);
    chain.unshift({
      indent: ind,
      key: m?.[2],
      item: /^\s*-\s/.test(l) || /^\s*\{\s*$/.test(l),
      line: i,
    });
  }
  // A JSON document's root brace has no key.
  while (chain.length > 1 && !chain[0]!.key) chain.shift();
  const top = chain[0]?.key;
  if (top !== "routes") return { top };
  // chain: routes > item > section > ...
  const itemIdx = chain.findIndex((c, k) => k > 0 && c.item);
  if (itemIdx < 0) return { top };
  const item = chain[itemIdx]!;
  let route: string | undefined;
  for (let i = item.line; i < lines.length; i++) {
    const l = lines[i]!;
    if (i > item.line && l.trim() && indentOf(l) <= item.indent) break;
    const m = PREFIX.exec(l);
    if (m) {
      route = m[1];
      break;
    }
  }
  // The section is the key right under the item (on the item line itself for "- match:").
  const below = chain[itemIdx + 1];
  let section = below?.key;
  if (!section && item.line === index) section = KEY.exec(lines[index]!)?.[2];
  if (section === "match" || section === "path_prefix") section = "match";
  return { route, section, top };
}

export function unifiedDiff(oldText: string, newText: string, context = 3): UnifiedDiff {
  const a = splitLines(oldText);
  const b = splitLines(newText);
  const lines = lineDiff(a, b);
  const changed = lines.map((l, i) => (l.op === "equal" ? -1 : i)).filter((i) => i >= 0);
  const hunks: Hunk[] = [];
  let k = 0;
  while (k < changed.length) {
    const first = changed[k]!;
    let last = first;
    while (k + 1 < changed.length && changed[k + 1]! - last <= context * 2 + 1) {
      k++;
      last = changed[k]!;
    }
    k++;
    const start = Math.max(0, first - context);
    const end = Math.min(lines.length, last + context + 1);
    const slice = lines.slice(start, end);
    const at = lines[first]!;
    const ctx =
      at.newLine !== undefined
        ? contextOf(b, at.newLine - 1)
        : at.oldLine !== undefined
          ? contextOf(a, at.oldLine - 1)
          : {};
    const label = ctx.route ?? (ctx.top && ctx.top !== "routes" ? ctx.top : undefined);
    const header = `@@ ${[label, ctx.route ? ctx.section : undefined].filter(Boolean).join(", ") || "rules"} @@`;
    hunks.push({ header, route: ctx.route, section: ctx.section, lines: slice });
  }
  const added = lines.filter((l) => l.op === "add").length;
  const removed = lines.filter((l) => l.op === "remove").length;
  const changedLines = lines
    .filter((l) => l.op === "add" && l.newLine !== undefined)
    .map((l) => l.newLine!);
  const routes = [...new Set(hunks.map((h) => h.route).filter((r): r is string => !!r))];
  return { hunks, added, removed, changedLines, routes };
}
