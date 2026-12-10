// The replay editor's state and the edits it sends (POST /captures/{id}/replay).
// Only what differs from the capture is sent; redacted headers are sent only
// when a value was typed, since their real values were never stored.

import type { CaptureDetail, ReplayEdits } from "@/lib/api/types";
import { parseJson } from "./jsonlines";

/** Headers the engine sets itself or refuses in edits; never shown as editable. */
const FIXED = new Set([
  "host",
  "content-length",
  "transfer-encoding",
  "connection",
  "upgrade",
  "te",
  "trailer",
  "keep-alive",
  "expect",
  "forwarded",
]);

export function editableHeader(name: string): boolean {
  const n = name.toLowerCase();
  return !FIXED.has(n) && !n.startsWith("x-forwarded-");
}

export interface HeaderEdit {
  name: string;
  /** The captured value; undefined for a header added in the editor. */
  original?: string;
  value: string;
  redacted: boolean;
  removed: boolean;
}

export interface EditorState {
  method: string;
  path: string;
  query: string;
  headers: HeaderEdit[];
  body: string;
}

/** The request body as the editor shows it: pretty JSON when it is JSON. */
export function displayBody(c: CaptureDetail): string {
  if (!c.req_body || c.req_body_encoding === "base64") return "";
  const j = parseJson(c.req_body);
  return j.ok ? JSON.stringify(j.value, null, 2) : c.req_body;
}

export function initialState(c: CaptureDetail): EditorState {
  const headers: HeaderEdit[] = [];
  for (const [name, values] of Object.entries(c.req_header ?? {})) {
    if (!editableHeader(name)) continue;
    const v = values[0] ?? "";
    const redacted = v === "[REDACTED]";
    headers.push({
      name,
      original: v,
      value: redacted ? "" : values.join(", "),
      redacted,
      removed: false,
    });
  }
  return { method: c.method, path: c.path, query: c.query ?? "", headers, body: displayBody(c) };
}

/** The edits that turn the capture into the edited request. */
export function buildEdits(c: CaptureDetail, st: EditorState): ReplayEdits {
  const edits: ReplayEdits = {};
  if (st.method !== c.method) edits.method = st.method;
  if (st.path !== c.path) edits.path = st.path;
  if (st.query !== (c.query ?? "")) edits.query = st.query;
  const set: Record<string, string> = {};
  const remove: string[] = [];
  for (const h of st.headers) {
    const name = h.name.trim();
    if (!name) continue;
    if (h.removed) {
      if (h.original !== undefined && !h.redacted) remove.push(name);
      continue;
    }
    if (h.redacted) {
      if (h.value !== "") set[name] = h.value;
      continue;
    }
    if (h.original === undefined || h.value !== h.original) set[name] = h.value;
  }
  if (Object.keys(set).length || remove.length) {
    edits.headers = {};
    if (Object.keys(set).length) edits.headers.set = set;
    if (remove.length) edits.headers.remove = remove;
  }
  if (st.body !== displayBody(c)) {
    // JSON stays JSON (the engine re-encodes it); anything else is sent as text.
    const j = parseJson(st.body);
    edits.body = j.ok ? j.value : st.body;
  } else if (c.req_truncated) {
    // An incomplete stored body cannot be replayed without a replacement.
    edits.body = st.body;
  }
  return edits;
}

/** 1-based numbers of the body lines that differ from the captured body. */
export function changedLines(original: string, edited: string): Set<number> {
  const a = original.split("\n");
  const b = edited.split("\n");
  const out = new Set<number>();
  // Lines equal from the start and from the end are unchanged; the rest is changed.
  let start = 0;
  while (start < a.length && start < b.length && a[start] === b[start]) start++;
  let endA = a.length - 1;
  let endB = b.length - 1;
  while (endA >= start && endB >= start && a[endA] === b[endB]) {
    endA--;
    endB--;
  }
  for (let i = start; i <= endB; i++) out.add(i + 1);
  return out;
}

export function editCount(e: ReplayEdits): number {
  return (
    (e.method ? 1 : 0) +
    (e.path ? 1 : 0) +
    (e.query !== undefined ? 1 : 0) +
    Object.keys(e.headers?.set ?? {}).length +
    (e.headers?.remove?.length ?? 0) +
    (e.body !== undefined ? 1 : 0)
  );
}
