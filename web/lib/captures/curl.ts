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

/**
 * Quotes a value for a POSIX shell: always single quotes (inside them nothing
 * is special), with each embedded quote closed, escaped and reopened.
 */
export function shellQuote(s: string): string {
  return `'${s.replace(/'/g, `'\\''`)}'`;
}

/** An HTTP method is an RFC 7230 token: visible ASCII without separators. */
export const METHOD_TOKEN = /^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/;

/** Comment text: one line, no control characters. */
function comment(s: string): string {
  return s.replace(/[\u0000-\u001f\u007f]/g, "?");
}

/**
 * Builds the curl command. `base` is the proxy's data-plane address as the
 * dashboard is configured with it, never the captured Host header (which the
 * client chose); the captured Host is shown as a comment only.
 */
export function toCurl(c: CaptureDetail, base = "http://localhost:8080"): string {
  const url = `${base.replace(/\/+$/, "")}${c.path}${c.query ? `?${c.query}` : ""}`;
  const lines: string[] = [];
  const redacted: string[] = [];
  const notes: string[] = [];
  const parts = ["curl"];
  if (!METHOD_TOKEN.test(c.method)) {
    notes.push(
      `# the captured method is not a valid HTTP token and was left out: ${comment(JSON.stringify(c.method))}`,
    );
  } else if (c.method !== "GET") {
    parts.push("-X", shellQuote(c.method));
  }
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
  if (c.host)
    notes.push(`# captured Host: ${comment(c.host)} (the command targets the proxy instead)`);
  if (redacted.length)
    notes.push(`# redacted at capture, supply your own: ${comment(redacted.join(", "))}`);
  if (c.req_body_encoding === "base64")
    notes.push("# binary body: decode req_body (base64) into body.bin");
  if (c.req_truncated) notes.push("# the stored body is incomplete");
  if (notes.length) out = `${notes.join("\n")}\n${out}`;
  return out;
}
