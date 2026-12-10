// "Copy as curl" for a captured request, for a POSIX shell or for
// PowerShell. Everything in a capture (method, path, query, headers, body)
// was chosen by the client that sent it, so the command must stay inert when
// pasted: every value is quoted for the target shell, a text body goes in
// --data-raw (curl reads a file for a --data-binary value starting with @),
// URL globbing is off, and characters no shell or curl should see are
// percent-encoded in the URL. There is no cmd.exe variant: cmd has no
// quoting that keeps arbitrary header values and bodies inert.
//
// Redacted header values were never stored, so those headers are left out
// and named in a comment; framing headers are left to curl.

import type { CaptureDetail } from "@/lib/api/types";

export type CurlShell = "posix" | "powershell";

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

/**
 * Quotes a value for a curl config file (`curl --config`): double quotes,
 * with backslash, quote and line breaks escaped, so the value stays on one
 * line and nothing in it is read as another option.
 */
export function configQuote(s: string): string {
  const esc = s.replace(/[\\"\n\r\t]/g, (c) =>
    c === "\n" ? "\\n" : c === "\r" ? "\\r" : c === "\t" ? "\\t" : `\\${c}`,
  );
  return `"${esc}"`;
}

/** An HTTP method or header name is an RFC 7230 token: visible ASCII without separators. */
export const METHOD_TOKEN = /^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/;

// RFC 3986 pchar (unreserved, sub-delims, ":" and "@") plus "/" and the "%"
// of existing escapes, less the sub-delims cmd.exe acts on ("!", "(", ")",
// and "&" in the path); the query also keeps "?" and its "&" separators,
// whose meaning encoding would change. Everything else (space, quotes,
// backtick, brackets, braces, "|", "\", "^", "<", ">", "#", control and
// non-ASCII characters) is percent-encoded as UTF-8. Servers decode the
// encoded sub-delims to the same characters.
const PATH_SAFE = /[A-Za-z0-9\-._~$'*+,;=:@/%]/;
const QUERY_SAFE = /[A-Za-z0-9\-._~$&'*+,;=:@/%?]/;

function encodeUrlPart(s: string, safe: RegExp): string {
  let out = "";
  for (const ch of s) {
    if (ch.length === 1 && safe.test(ch)) {
      out += ch;
      continue;
    }
    for (const b of new TextEncoder().encode(ch)) {
      out += `%${b.toString(16).toUpperCase().padStart(2, "0")}`;
    }
  }
  return out;
}

/** The request URL: the configured proxy plus the captured path and query, encoded. */
export function curlUrl(c: CaptureDetail, base: string): string {
  const query = c.query ? `?${encodeUrlPart(c.query, QUERY_SAFE)}` : "";
  return `${base.replace(/\/+$/, "")}${encodeUrlPart(c.path, PATH_SAFE)}${query}`;
}

/**
 * Comment text: one line of plain characters. zsh without
 * interactivecomments parses a pasted "# ..." line as a command, so nothing
 * a shell expands or globs may remain.
 */
function comment(s: string): string {
  return s.replace(/[^A-Za-z0-9 ._:,/+-]/g, "_");
}

const SHELL_LINE: Record<CurlShell, string> = {
  posix: "# For a POSIX shell: sh, bash, zsh. Not for PowerShell or cmd.exe.",
  powershell: "# For PowerShell, with curl.exe. Not for cmd.exe or a POSIX shell.",
};

interface CurlRequest {
  method?: string;
  url: string;
  headers: string[];
  body?: { raw: string } | { file: string };
}

/**
 * Builds the curl command. `base` is the proxy's data-plane address as the
 * dashboard is configured with it, never the captured Host header (which the
 * client chose); the captured Host is shown as a comment only.
 */
export function toCurl(
  c: CaptureDetail,
  base = "http://localhost:8080",
  shell: CurlShell = "posix",
): string {
  const notes: string[] = [SHELL_LINE[shell]];
  const req: CurlRequest = { url: curlUrl(c, base), headers: [] };
  if (!METHOD_TOKEN.test(c.method)) {
    notes.push(
      `# the captured method is not a valid HTTP token and was left out: ${comment(JSON.stringify(c.method))}`,
    );
  } else if (c.method !== "GET") {
    req.method = c.method;
  }
  const redacted: string[] = [];
  const broken: string[] = [];
  let badName = false;
  for (const [name, values] of Object.entries(c.req_header ?? {})) {
    if (SKIP.has(name.toLowerCase())) continue;
    if (!METHOD_TOKEN.test(name)) {
      badName = true;
      continue;
    }
    for (const v of values) {
      if (v === "[REDACTED]") {
        if (!redacted.includes(name)) redacted.push(name);
      } else if (/[\r\n\0]/.test(v)) {
        if (!broken.includes(name)) broken.push(name);
      } else {
        req.headers.push(`${name}: ${v}`);
      }
    }
  }
  if (c.req_body) {
    req.body = c.req_body_encoding === "base64" ? { file: "body.bin" } : { raw: c.req_body };
  }

  if (c.host)
    notes.push(`# captured Host: ${comment(c.host)} - the command targets the proxy instead`);
  if (redacted.length)
    notes.push(`# redacted at capture, supply your own: ${comment(redacted.join(", "))}`);
  if (badName) notes.push("# header names that are not HTTP tokens were left out");
  if (broken.length)
    notes.push(`# header values with line breaks were left out: ${comment(broken.join(", "))}`);
  if (c.req_body_encoding === "base64")
    notes.push("# binary body: decode req_body from base64 into body.bin");
  if (c.req_truncated) notes.push("# the stored body is incomplete");

  const command = shell === "powershell" ? powershell(req) : posix(req);
  return `${notes.join("\n")}\n${command}`;
}

/** One curl command line, every value in single quotes. */
function posix(req: CurlRequest): string {
  const first = ["curl", "--globoff"];
  if (req.method) first.push("-X", shellQuote(req.method));
  first.push(shellQuote(req.url));
  const lines = [first.join(" ")];
  for (const h of req.headers) lines.push(`-H ${shellQuote(h)}`);
  if (req.body && "raw" in req.body) lines.push(`--data-raw ${shellQuote(req.body.raw)}`);
  else if (req.body) lines.push(`--data-binary @${req.body.file}`);
  return lines.join(" \\\n  ");
}

/**
 * PowerShell: the request is written as a curl config and piped to curl.exe
 * from a single-quoted here-string. Nothing inside a here-string is expanded,
 * and it ends only at a line starting with '@, which no config line can (each
 * starts with an option name and keeps its value on one line). This avoids
 * passing values as native arguments, whose quoting differs between Windows
 * PowerShell 5.1 and PowerShell 7. The UTF-8 output encoding (5.1 defaults to
 * ASCII for pipes into programs) is set inside the script block only. Under a
 * UTF-8 console code page (chcp 65001, Windows Terminal profiles) 5.1 also
 * puts a byte order mark in front of the piped text, which curl reads as part
 * of the first option name; the console input encoding is set to UTF-8
 * without one for the pipe and restored after it (the try blocks keep a host
 * without a console working).
 */
function powershell(req: CurlRequest): string {
  const config = [`url = ${configQuote(req.url)}`, "globoff"];
  if (req.method) config.push(`request = ${configQuote(req.method)}`);
  for (const h of req.headers) config.push(`header = ${configQuote(h)}`);
  if (req.body && "raw" in req.body) config.push(`data-raw = ${configQuote(req.body.raw)}`);
  else if (req.body) config.push(`data-binary = ${configQuote(`@${req.body.file}`)}`);
  return [
    "& {",
    "$OutputEncoding = [System.Text.UTF8Encoding]::new($false)",
    "$cp = $null; try { $cp = [Console]::InputEncoding; [Console]::InputEncoding = $OutputEncoding } catch {}",
    "@'",
    ...config,
    "'@ | curl.exe --config -",
    "try { if ($cp) { [Console]::InputEncoding = $cp } } catch {}",
    "}",
  ].join("\n");
}
