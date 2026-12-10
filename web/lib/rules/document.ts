// Parsing a rules document (YAML or JSON) while keeping source positions, so
// problems found on the parsed value can be pointed at in the editor.

import {
  isMap,
  isPair,
  isScalar,
  isSeq,
  LineCounter,
  Document as YamlDocument,
  parseDocument,
  visit,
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

/** Finds the first scalar value equal to `text` anywhere in the document. */
export function findScalar(p: ParsedDoc, text: string): Range | undefined {
  let found: Range | undefined;
  const walk = (n: unknown) => {
    if (found || !n) return;
    if (isScalar(n)) {
      if (String(n.value) === text && n.range)
        found = rangeOf(p.lines, p.text, n.range[0], n.range[1]);
    } else if (isMap(n)) {
      for (const it of n.items) if (isPair(it)) walk(it.value);
    } else if (isSeq(n)) {
      for (const it of n.items) walk(it);
    }
  };
  walk(p.doc.contents);
  return found;
}

// Key order the engine documents, so a rendered rule set reads like the docs
// (the API answers with alphabetically sorted keys).
const ORDER: Record<string, string[]> = {
  root: ["version", "upstreams", "routes"],
  route: [
    "match",
    "upstream",
    "rate_limit",
    "breaker",
    "faults",
    "retry",
    "hedge",
    "timeout",
    "body_timeout",
  ],
  match: ["path_prefix", "method"],
  rate_limit: ["algo", "limit", "window", "key"],
  breaker: ["error_rate", "min_requests", "open_for"],
  fault: ["type", "ms", "jitter_ms", "code", "body", "probability"],
  retry: ["attempts", "budget_ratio", "min_per_second", "on", "backoff"],
  hedge: ["after", "max_extra", "budget_ratio", "min_delay", "max_delay"],
  upstream: ["url", "endpoints"],
};

function ordered(obj: unknown, kind: string): unknown {
  if (!obj || typeof obj !== "object" || Array.isArray(obj)) return obj;
  const o = obj as Record<string, unknown>;
  const keys = ORDER[kind] ?? [];
  // Own keys only, and Object.fromEntries rather than assignment: a key named
  // "__proto__" or "constructor" is kept as data, never read from or written
  // to the prototype.
  const own = Object.keys(o);
  const first = keys.filter((k) => own.includes(k));
  const rest = own.filter((k) => !keys.includes(k));
  return Object.fromEntries([...first, ...rest].map((k) => [k, o[k]]));
}

/** Puts every object of a rule set in the documented key order. */
export function canonicalize(value: unknown): unknown {
  const root = ordered(value, "root") as Record<string, unknown>;
  if (!root || typeof root !== "object") return value;
  if (root.upstreams && typeof root.upstreams === "object") {
    const ups = root.upstreams as Record<string, unknown>;
    root.upstreams = Object.fromEntries(
      Object.keys(ups).map((k) => [k, ordered(ups[k], "upstream")]),
    );
  }
  if (Array.isArray(root.routes)) {
    root.routes = root.routes.map((r) => {
      const route = ordered(r, "route") as Record<string, unknown>;
      if (!route || typeof route !== "object") return r;
      for (const k of ["match", "rate_limit", "breaker", "retry", "hedge"]) {
        if (Object.hasOwn(route, k)) route[k] = ordered(route[k], k);
      }
      if (Array.isArray(route.faults)) route.faults = route.faults.map((f) => ordered(f, "fault"));
      return route;
    });
  }
  return root;
}

/**
 * Renders YAML in the compact style of the docs: block structure for the
 * rule set, flow style for leaf mappings and scalar lists
 * (`rate_limit: { algo: sliding_window, limit: 100, window: 1s }`).
 */
export function toYaml(value: unknown): string {
  const doc = new YamlDocument(value);
  visit(doc, {
    Map(_, node) {
      if (
        node.items.every(
          (it) => isScalar(it.value) || (isSeq(it.value) && it.value.items.every(isScalar)),
        )
      ) {
        node.flow = true;
      }
    },
    Seq(_, node) {
      if (node.items.every(isScalar)) node.flow = true;
    },
  });
  return doc.toString({ indent: 2, lineWidth: 0, flowCollectionPadding: true });
}

/** Converts between formats; the result is the engine's canonical shape. */
export function convert(value: unknown, to: Format): string {
  const v = canonicalize(structuredClone(value));
  if (to === "json") return JSON.stringify(v, null, 2) + "\n";
  return toYaml(v);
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
