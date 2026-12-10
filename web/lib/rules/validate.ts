// The editor's validation flow, independent of Monaco: parse the text, check
// it against the rule schema, and map the engine's own problems (from
// POST /rules/validate) onto the same source ranges.

import { Validator, type OutputUnit } from "@cfworker/json-schema";
import {
  findKey,
  findScalar,
  locate,
  parsePathText,
  parseRules,
  pathText,
  wholeLine,
  type ParsedDoc,
  type PathSeg,
  type Range,
} from "./document";
import { RULES_SCHEMA, type JsonSchema } from "./schema";

export type ProblemSource = "parse" | "schema" | "server";

export interface Problem {
  source: ProblemSource;
  severity: "error" | "warning";
  message: string;
  /** "routes[0].match.path_prefix", when the problem has a place. */
  path?: string;
  range: Range;
}

const DURATION_KEYS = new Set([
  "window",
  "open_for",
  "timeout",
  "body_timeout",
  "backoff",
  "min_delay",
  "max_delay",
]);

// Wrapper keywords: their errors repeat what a nested keyword says.
const WRAPPERS = new Set([
  "properties",
  "items",
  "$ref",
  "allOf",
  "anyOf",
  "oneOf",
  "if",
  "then",
  "else",
  "prefixItems",
  "additionalItems",
  "unevaluatedProperties",
]);

const validators = new WeakMap<object, Validator>();

function validatorFor(schema: JsonSchema): Validator {
  let v = validators.get(schema);
  if (!v) {
    v = new Validator(schema as never, "2020-12", false);
    validators.set(schema, v);
  }
  return v;
}

function pointerToPath(pointer: string): PathSeg[] {
  return pointer
    .replace(/^#\/?/, "")
    .split("/")
    .filter((s) => s !== "")
    .map((s) => s.replace(/~1/g, "/").replace(/~0/g, "~"))
    .map((s) => (/^\d+$/.test(s) ? Number(s) : s));
}

function getAt(value: unknown, path: PathSeg[]): unknown {
  let v = value;
  for (const seg of path) {
    if (v === null || typeof v !== "object") return undefined;
    v = (v as Record<string, unknown>)[String(seg)];
  }
  return v;
}

function describe(unit: OutputUnit, path: PathSeg[], value: unknown): string | undefined {
  const key = path[path.length - 1];
  const err = unit.error.replace(/\.$/, "");
  switch (unit.keyword) {
    case "required": {
      const m = /property "([^"]+)"/.exec(unit.error);
      return m ? `${m[1]} is required` : err;
    }
    case "type": {
      const m = /Expected "([^"]+)"/.exec(unit.error);
      return m?.[1] ? `expected ${m[1].replace(/","/g, " or ").replace(/"/g, "")}` : err;
    }
    case "enum":
    case "const": {
      const m = /\[(.*)\]/.exec(unit.error);
      return m?.[1] ? `want one of ${m[1].replace(/"/g, "")}` : err;
    }
    case "pattern": {
      if (typeof key === "string" && DURATION_KEYS.has(key))
        return "must be a duration such as 250ms or 10s";
      if (key === "after") return "want a percentile p50 to p99.9 or a duration";
      if (key === "key") return "want empty, ip or header:<Name>";
      if (key === "path_prefix") return "must start with /";
      if (key === "url" || typeof key === "number") return "want an absolute http(s) URL";
      return "has the wrong form";
    }
    case "minimum":
    case "maximum":
    case "exclusiveMinimum":
    case "exclusiveMaximum":
    case "minLength":
    case "maxLength":
    case "maxItems":
    case "maxProperties":
      return err.charAt(0).toLowerCase() + err.slice(1);
    case "false": {
      // A field a fault type does not take (code on a delay, ms on a status).
      const parent = getAt(value, path.slice(0, -1)) as { type?: unknown } | undefined;
      if (parent && typeof parent.type === "string")
        return `${String(key)} does not apply to ${parent.type} faults`;
      return undefined; // reported by additionalProperties on the parent
    }
    default:
      return err;
  }
}

/** Schema problems of a parsed value, mapped onto the document. */
export function schemaProblems(
  p: ParsedDoc,
  schema: JsonSchema = RULES_SCHEMA as unknown as JsonSchema,
): Problem[] {
  if (p.value === undefined) return [];
  if (p.value === null || typeof p.value !== "object" || Array.isArray(p.value)) {
    return [
      {
        source: "schema",
        severity: "error",
        message: "the rules must be a mapping with a routes list",
        range: wholeLine(1, p.text),
      },
    ];
  }
  const result = validatorFor(schema).validate(p.value);
  if (result.valid) return [];
  const out: Problem[] = [];
  const seen = new Set<string>();
  for (const unit of result.errors) {
    if (WRAPPERS.has(unit.keyword)) continue;
    let path = pointerToPath(unit.instanceLocation);
    let message: string | undefined;
    if (unit.keyword === "additionalProperties") {
      const m = /Property "([^"]+)"/.exec(unit.error);
      if (!m) continue;
      path = [...path, m[1]!];
      message = `unknown field ${m[1]}`;
    } else {
      message = describe(unit, path, p.value);
    }
    if (!message) continue;
    const where = pathText(path);
    const text = where ? `${where}: ${message}` : message;
    if (seen.has(text)) continue;
    seen.add(text);
    out.push({
      source: "schema",
      severity: "error",
      message: text,
      path: where || undefined,
      range: locate(p, path).range,
    });
  }
  return out;
}

/**
 * Maps the engine's validation details onto the document. Details look like
 * "routes[0]: match.path_prefix must start with /",
 * "routes[2]: faults[0].probability must be in [0, 1]",
 * "upstreams.x: needs url or endpoints", or a decode error naming a field.
 */
export function serverProblems(p: ParsedDoc, details: string[]): Problem[] {
  return details.map((d) => {
    const head = /^(routes\[\d+\]|upstreams\.[^:\s]+|routes|upstreams):\s*(.*)$/s.exec(d);
    if (head) {
      const base = parsePathText(head[1]!);
      const rest = head[2]!;
      const token = /^([a-z_]+(?:\[\d+\])?(?:\.[a-z_]+(?:\[\d+\])?)*)/.exec(rest)?.[1];
      let best = locate(p, base);
      if (token) {
        const full = [...base, ...parsePathText(token)];
        const found = locate(p, full);
        if (found.depth > best.depth) best = found;
      }
      return {
        source: "server" as const,
        severity: "error" as const,
        message: d,
        path: head[1],
        range: best.range,
      };
    }
    const field = /field (\S+) not found in type/.exec(d);
    const scalar = /cannot unmarshal !!\w+ `([^`]*)` into ([\w.]+)/.exec(d);
    if (scalar) {
      const r = findScalar(p, scalar[1]!);
      const into = scalar[2] === "time.Duration" ? "a duration such as 250ms or 10s" : scalar[2];
      return {
        source: "server" as const,
        severity: "error" as const,
        message: `${scalar[1]} is not ${into}`,
        range: r ?? wholeLine(1, p.text),
      };
    }
    const msg = d.replace(/^decode rules: /, "").replace(/\s*\n\s*/g, " ");
    if (field) {
      const r = findKey(p, field[1]!);
      return {
        source: "server" as const,
        severity: "error" as const,
        message: `unknown field ${field[1]}`,
        range: r ?? wholeLine(1, p.text),
      };
    }
    return {
      source: "server" as const,
      severity: "error" as const,
      message: msg,
      range: wholeLine(1, p.text),
    };
  });
}

export interface LocalResult {
  parsed: ParsedDoc;
  problems: Problem[];
}

/** Everything the browser can check by itself: syntax and schema. */
export function localCheck(text: string, schema?: JsonSchema): LocalResult {
  const parsed = parseRules(text);
  const problems: Problem[] = parsed.errors.map((e) => ({
    source: "parse",
    severity: "error",
    message: e.message,
    range: e.range,
  }));
  if (problems.length === 0) problems.push(...schemaProblems(parsed, schema));
  return { parsed, problems: sortProblems(problems) };
}

export function sortProblems(ps: Problem[]): Problem[] {
  return [...ps].sort(
    (a, b) => a.range.startLine - b.range.startLine || a.range.startColumn - b.range.startColumn,
  );
}

/** Drops server problems that repeat a schema problem on the same line. */
export function mergeProblems(local: Problem[], server: Problem[]): Problem[] {
  const lines = new Set(local.map((p) => p.range.startLine));
  return sortProblems([...local, ...server.filter((s) => !lines.has(s.range.startLine))]);
}

export interface RulesSummary {
  routes: number;
  upstreams: string[];
  faultProbabilities: number[];
  missingUpstreams: string[];
}

/** Facts about a valid rule set, for the inspector's check sentences. */
export function summarize(value: unknown): RulesSummary | undefined {
  if (!value || typeof value !== "object") return undefined;
  const v = value as {
    routes?: { upstream?: unknown; faults?: { probability?: unknown }[] }[];
    upstreams?: Record<string, unknown>;
  };
  const routes = Array.isArray(v.routes) ? v.routes : [];
  const names = Object.keys(v.upstreams ?? {});
  const used = [
    ...new Set(routes.map((r) => r.upstream).filter((u): u is string => typeof u === "string")),
  ];
  return {
    routes: routes.length,
    upstreams: used,
    faultProbabilities: routes.flatMap((r) =>
      (r.faults ?? []).map((f) => f.probability).filter((x): x is number => typeof x === "number"),
    ),
    missingUpstreams: names.length
      ? used.filter((u) => !names.includes(u) && !/^https?:\/\//.test(u))
      : [],
  };
}
