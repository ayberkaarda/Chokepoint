// "Copy as curl" for a captured request. Redacted header values were never
// stored, so those headers are left out and named in a comment; framing
// headers are left to curl.

import type { CaptureDetail } from "@/lib/api/types";

const SKIP = new Set([
  "content-length",
  "connection",
  "transfer-encoding",
  "keep-alive",
  "te",
  "trailer",
  "upgrade",
  "host",
]);

/** Quotes a value for a POSIX shell. */
export function shellQuote(s: string): string {
  if (/^[A-Za-z0-9_\-.,/:=@%+]+$/.test(s)) return s;
  return `'${s.replace(/'/g, `'\\''`)}'`;
}

export function toCurl(c: CaptureDetail, base = "http://localhost:8080"): string {
  const url = `${base.replace(/\/+$/, "")}${c.path}${c.query ? `?${c.query}` : ""}`;
  const lines: string[] = [];
  const redacted: string[] = [];
  const parts = ["curl"];
  if (c.method !== "GET") parts.push("-X", c.method);
  parts.push(shellQuote(url));
  lines.push(parts.join(" "));
  for (const [name, values] of Object.entries(c.req_header ?? {})) {
    if (SKIP.has(name.toLowerCase())) continue;
    for (const v of values) {
      if (v === "[REDACTED]") {
        if (!redacted.includes(name)) redacted.push(name);
        continue;
      }
      lines.push(`-H ${shellQuote(`${name}: ${v}`)}`);
    }
  }
  if (c.req_body) {
    if (c.req_body_encoding === "base64") {
      lines.push("--data-binary @body.bin");
    } else {
      lines.push(`--data-binary ${shellQuote(c.req_body)}`);
    }
  }
  let out = lines.join(" \\\n  ");
  const notes: string[] = [];
  if (redacted.length) notes.push(`# redacted at capture, supply your own: ${redacted.join(", ")}`);
  if (c.req_body_encoding === "base64")
    notes.push("# binary body: decode req_body (base64) into body.bin");
  if (c.req_truncated) notes.push("# the stored body is incomplete");
  if (notes.length) out = `${notes.join("\n")}\n${out}`;
  return out;
}
