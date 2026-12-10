// Parsing a rules document (YAML or JSON) while keeping source positions, so
// problems found on the parsed value can be pointed at in the editor.

import {
  isMap,
  isPair,
  isScalar,
  isSeq,
  LineCounter,
  parseDocument,
  stringify,
  type Document,
  type Node as YamlNode,
} from "yaml";

export type Format = "yaml" | "json";
export type PathSeg = string | number;

/** A 1-based range, end column exclusive (Monaco's convention). */
export interface Range {
  startLine: number;
  startColumn: number;
  endLine: number;
  endColumn: number;
}

export interface ParsedDoc {
  text: string;
  doc: Document.Parsed;
  lines: LineCounter;
  /** The plain value, or undefined when the text does not parse. */
  value: unknown;
  errors: { message: string; range: Range }[];
}

export function parseRules(text: string): ParsedDoc {
  const lines = new LineCounter();
  const doc = parseDocument(text, {
    lineCounter: lines,
    prettyErrors: false,
    uniqueKeys: true,
    strict: true,
  });
  const errors = doc.errors.map((e) => ({
    message: cleanYamlMessage(e.message),
    range: rangeOf(lines, text, e.pos[0], Math.max(e.pos[1], e.pos[0] + 1)),
  }));
  let value: unknown = undefined;
  if (errors.length === 0) {
    try {
      value = doc.toJS({ maxAliasCount: 0 });
    } catch (e) {
      errors.push({ message: String((e as Error).message), range: wholeLine(1, text) });
    }
  }
  return { text, doc, lines, value, errors };
}

function cleanYamlMessage(m: string): string {
  return m.split("\n")[0]!.replace(/ at line \d+, column \d+:?$/, "");
}

export function rangeOf(lines: LineCounter, text: string, start: number, end: number): Range {
  const s = lines.linePos(Math.min(start, text.length));
  // Keep a range on one line: Monaco squiggles read best that way.
  const lineEnd = text.indexOf("\n", start);
  const stop = lineEnd >= 0 ? Math.min(end, lineEnd) : end;
  const e = lines.linePos(Math.min(Math.max(stop, start + 1), text.length));
  if (e.line !== s.line || e.col <= s.col) {
    return { startLine: s.line, startColumn: s.col, endLine: s.line, endColumn: s.col + 1 };
  }
  return { startLine: s.line, startColumn: s.col, endLine: e.line, endColumn: e.col };
}

export function wholeLine(line: number, text: string): Range {
  const l = text.split("\n")[line - 1] ?? "";
  const first = l.search(/\S/);
  return {
    startLine: line,
    startColumn: first >= 0 ? first + 1 : 1,
    endLine: line,
    endColumn: Math.max(l.length + 1, 2),
  };
}

export interface Located {
  range: Range;
  /** How many path segments were found; less than the path length when it stops early. */
  depth: number;
}

/**
 * Finds the source range for a path into the document: the key of a mapping
 * entry, the value of a scalar, or the first line of a list item. Stops at
 * the deepest segment that exists.
 */
export function locate(p: ParsedDoc, path: PathSeg[]): Located {
  let node: unknown = p.doc.contents;
  let range: Range = wholeLine(1, p.text);
  let depth = 0;
  for (const seg of path) {
    if (isMap(node)) {
      const pair = node.items.find(
        (it) => isPair(it) && isScalar(it.key) && String(it.key.value) === String(seg),
      );
      if (!pair) break;
      const key = pair.key as YamlNode;
      const val = pair.value as YamlNode | null;
      if (val && isScalar(val) && val.range) {
        // A scalar entry: the key through the value.
        range = rangeOf(p.lines, p.text, key.range![0], val.range[1]);
      } else if (key.range) {
        range = rangeOf(p.lines, p.text, key.range[0], key.range[1]);
      }
      node = val;
    } else if (isSeq(node) && typeof seg === "number") {
      const item = node.items[seg] as YamlNode | undefined;
      if (!item || !item.range) break;
      range = rangeOf(p.lines, p.text, item.range[0], item.range[1]);
      node = item;
    } else {
      break;
    }
    depth++;
  }
  return { range, depth };
}

/** Finds the first mapping key with this name anywhere in the document. */
export function findKey(p: ParsedDoc, name: string): Range | undefined {
  let found: Range | undefined;
  const walk = (n: unknown) => {
    if (found) return;
    if (isMap(n)) {
      for (const it of n.items) {
        if (
          isPair(it) &&
          isScalar(it.key) &&
          String(it.key.value) === name &&
          (it.key as YamlNode).range
        ) {
          const r = (it.key as YamlNode).range!;
          found = rangeOf(p.lines, p.text, r[0], r[1]);
          return;
        }
        if (isPair(it)) walk(it.value);
      }
    } else if (isSeq(n)) {
      for (const it of n.items) walk(it);
    }
  };
  walk(p.doc.contents);
  return found;
}

/** Converts between formats; the result is the engine's canonical shape. */
export function convert(value: unknown, to: Format): string {
  if (to === "json") return JSON.stringify(value, null, 2) + "\n";
  return stringify(value, { indent: 2, lineWidth: 0 });
}

/** "routes[0].faults[1].probability" from a path. */
export function pathText(path: PathSeg[]): string {
  let s = "";
  for (const seg of path) {
    if (typeof seg === "number") s += `[${seg}]`;
    else s += s ? `.${seg}` : seg;
  }
  return s;
}

/** Parses "routes[0].faults[1].probability" into a path. */
export function parsePathText(t: string): PathSeg[] {
  const out: PathSeg[] = [];
  for (const m of t.matchAll(/([^.[\]]+)|\[(\d+)\]/g)) {
    if (m[2] !== undefined) out.push(Number(m[2]));
    else if (m[1] !== undefined) out.push(m[1]);
  }
  return out;
}

export interface RouteBlock {
  index: number;
  label: string;
  startLine: number;
  endLine: number;
}

/** Line spans of each route item, for "?route=" reveal and hunk headers. */
export function routeBlocks(p: ParsedDoc): RouteBlock[] {
  const contents = p.doc.contents;
  if (!isMap(contents)) return [];
  const routes = contents.items.find(
    (it) => isPair(it) && isScalar(it.key) && it.key.value === "routes",
  );
  if (!routes || !isPair(routes) || !isSeq(routes.value)) return [];
  return routes.value.items.flatMap((item, index) => {
    const n = item as YamlNode;
    if (!n.range) return [];
    const start = p.lines.linePos(n.range[0]).line;
    const endOff = Math.max(n.range[0], n.range[1] - 1);
    const end = p.lines.linePos(Math.min(endOff, p.text.length)).line;
    let label = `route ${index}`;
    if (isMap(n)) {
      const match = n.get("match", true);
      if (isMap(match)) {
        const pp = match.get("path_prefix");
        if (typeof pp === "string") label = pp;
      }
    }
    return [{ index, label, startLine: start, endLine: end }];
  });
}
