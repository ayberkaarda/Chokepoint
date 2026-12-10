// Tokenizer for the capture filter language (docs/api.md, GET /captures):
// space-separated terms, all of which must match; `field:value` terms,
// free text, quoted text, and a leading `-` that negates a term. Used to
// highlight the filter bar and to flag terms the engine would refuse before
// the request is sent. The engine stays the authority: its 400 details are
// shown as they are.

export const FIELDS = ["route", "path", "method", "host", "upstream", "status", "latency"] as const;
export type Field = (typeof FIELDS)[number];

export type TokenKind = "space" | "neg" | "field" | "colon" | "op" | "value" | "text" | "quoted";

export interface Token {
  kind: TokenKind;
  text: string;
  start: number;
  end: number;
  /** Set on every token of a malformed term. */
  error?: string;
}

export interface Term {
  start: number;
  end: number;
  negated: boolean;
  field?: string;
  op?: string;
  value: string;
  error?: string;
}

const OPS = [">=", "<=", ">", "<"];

function readTerm(q: string, i: number): { end: number; quoted: boolean; closed: boolean } {
  // A term runs to the next space outside quotes.
  let j = i;
  let inQuote = false;
  let quoted = false;
  let closed = true;
  while (j < q.length) {
    const c = q[j]!;
    if (inQuote) {
      if (c === "\\" && j + 1 < q.length) {
        j += 2;
        continue;
      }
      if (c === '"') inQuote = false;
      j++;
      continue;
    }
    if (c === '"') {
      inQuote = true;
      quoted = true;
      j++;
      continue;
    }
    if (c === " " || c === "\t") break;
    j++;
  }
  if (inQuote) closed = false;
  return { end: j, quoted, closed };
}

function checkValue(field: string, op: string, value: string): string | undefined {
  if (value === "") return `${field}: value missing`;
  if (field === "status") {
    if (op) return /^\d{3}$/.test(value) ? undefined : `status: compare with a code such as 400`;
    if (/^\d{3}$/.test(value) || /^[1-5]xx$/i.test(value)) return undefined;
    return `status: use a code like 503, a class like 5xx or a comparison like >=400`;
  }
  if (field === "latency") {
    if (!op) return "latency: needs a comparison such as >300ms";
    return /^\d+(\.\d+)?(us|µs|ms|s|m)?$/.test(value)
      ? undefined
      : "latency: use a duration such as 300ms or 1s";
  }
  if (op) return `${field}: comparisons apply to status and latency only`;
  if (field === "method") {
    return value.split(",").every((m) => /^[A-Za-z]+$/.test(m))
      ? undefined
      : "method: use names such as GET,POST";
  }
  return undefined;
}

/** Parses a filter into terms with their positions and any problem found. */
export function parseTerms(q: string): Term[] {
  const terms: Term[] = [];
  let i = 0;
  while (i < q.length) {
    if (q[i] === " " || q[i] === "\t") {
      i++;
      continue;
    }
    const start = i;
    const { end, quoted, closed } = readTerm(q, i);
    let body = q.slice(start, end);
    const negated = body.startsWith("-") && body.length > 1;
    if (negated) body = body.slice(1);
    const term: Term = { start, end, negated, value: body };
    if (!closed) term.error = "unclosed quote";
    const colon = body.indexOf(":");
    if (!body.startsWith('"') && colon > 0) {
      const field = body.slice(0, colon).toLowerCase();
      let rest = body.slice(colon + 1);
      let op = "";
      for (const o of OPS) {
        if (rest.startsWith(o)) {
          op = o;
          rest = rest.slice(o.length);
          break;
        }
      }
      term.field = body.slice(0, colon);
      term.op = op;
      term.value = rest;
      if (!(FIELDS as readonly string[]).includes(field)) {
        term.error ??= `unknown field "${term.field}"; quote text that contains a colon`;
      } else {
        term.error ??= checkValue(field, op, rest);
      }
    } else if (quoted) {
      term.value = body;
    }
    terms.push(term);
    i = end;
  }
  return terms;
}

/** Splits a filter into tokens for highlighting, covering every character. */
export function tokenize(q: string): Token[] {
  const tokens: Token[] = [];
  let pos = 0;
  const push = (kind: TokenKind, start: number, end: number, error?: string) => {
    if (end > start) tokens.push({ kind, text: q.slice(start, end), start, end, error });
  };
  for (const t of parseTerms(q)) {
    push("space", pos, t.start);
    let p = t.start;
    if (t.negated) {
      push("neg", p, p + 1, t.error);
      p++;
    }
    if (t.field !== undefined) {
      push("field", p, p + t.field.length, t.error);
      p += t.field.length;
      push("colon", p, p + 1, t.error);
      p++;
      const op = t.op ?? "";
      push("op", p, p + op.length, t.error);
      p += op.length;
      push("value", p, t.end, t.error);
    } else {
      push(q[p] === '"' ? "quoted" : "text", p, t.end, t.error);
    }
    pos = t.end;
  }
  push("space", pos, q.length);
  return tokens;
}

/** Problems found in a filter, one line each (empty when it looks valid). */
export function filterProblems(q: string): string[] {
  if (new TextEncoder().encode(q).length > 1024) return ["a filter is at most 1024 bytes"];
  const terms = parseTerms(q);
  const out = terms.filter((t) => t.error).map((t) => `${q.slice(t.start, t.end)}: ${t.error}`);
  if (terms.length > 32) out.push("a filter is at most 32 terms");
  return out;
}

/** Adds a term unless an identical one is already there. */
export function addTerm(q: string, term: string): string {
  const terms = parseTerms(q).map((t) => q.slice(t.start, t.end));
  if (terms.includes(term)) return q;
  return [...terms, term].join(" ");
}

/** Removes every occurrence of a term. */
export function removeTerm(q: string, term: string): string {
  return parseTerms(q)
    .map((t) => q.slice(t.start, t.end))
    .filter((t) => t !== term)
    .join(" ");
}
