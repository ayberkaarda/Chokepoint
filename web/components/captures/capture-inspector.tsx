"use client";

import { useState } from "react";
import {
  Button,
  ButtonLink,
  EmptyState,
  ErrorState,
  SectionTitle,
  Skeleton,
} from "@/components/ui/ui";
import type { CaptureDetail, HeaderMap, RulesVersion } from "@/lib/api/types";
import { toCurl, type CurlShell } from "@/lib/captures/curl";
import { parseJson } from "@/lib/captures/jsonlines";
import { header, statusText } from "@/lib/captures/stream";
import { bytes, clockMs, msText, statusTone } from "@/lib/format";
import { useProxyUrl } from "@/components/live/proxy-url";
import s from "./captures.module.css";
import { delayFault } from "./use-rules";

const REDACTED = "[REDACTED]";

export function HeaderList({ headers, label }: { headers?: HeaderMap; label: string }) {
  const entries = Object.entries(headers ?? {});
  if (entries.length === 0) return <p className="c-ink3">No headers.</p>;
  return (
    <dl className={s.headers} aria-label={label}>
      {entries.flatMap(([name, values]) =>
        values.map((v, i) => (
          <div key={`${name}-${i}`} style={{ display: "contents" }}>
            <dt>{name}</dt>
            <dd>
              {v === REDACTED ? (
                <span className={s.redacted}>
                  <span aria-hidden="true">••••••••</span>
                  <span className={s.redactedChip}>redacted</span>
                </span>
              ) : (
                v
              )}
            </dd>
          </div>
        )),
      )}
    </dl>
  );
}

export function BodyView({
  body,
  encoding,
  truncated,
  size,
  label,
}: {
  body?: string;
  encoding?: "base64";
  truncated?: boolean;
  size?: number;
  label: string;
}) {
  if (!body) return <p className="c-ink3">No body.</p>;
  if (encoding === "base64") {
    return (
      <p className="c-ink2">
        Binary body, {bytes(size)} (stored as base64{truncated ? ", cut at the body limit" : ""}).
      </p>
    );
  }
  const json = parseJson(body);
  const text = json.ok ? JSON.stringify(json.value, null, 2) : body;
  return (
    <>
      <pre className={s.code} aria-label={label} tabIndex={0}>
        {text}
      </pre>
      {truncated && <p className="c-ink3">Cut at the capture body limit.</p>}
    </>
  );
}

/** Timing bar: total time, with the fault's hold in accent when a delay fault fired. */
function Timing({ c, rules }: { c: CaptureDetail; rules?: RulesVersion }) {
  const fault = header(c.resp_header, "X-Chokepoint-Fault");
  const delay = fault?.startsWith("delay") ? delayFault(rules, c.route) : undefined;
  const held = delay?.ms !== undefined ? Math.min(delay.ms, c.duration_ms) : undefined;
  const rest = held !== undefined ? Math.max(0, c.duration_ms - held) : c.duration_ms;
  return (
    <>
      <SectionTitle>Timing, {msText(c.duration_ms)} total</SectionTitle>
      <div
        className={s.timing}
        role="img"
        aria-label={`Total ${msText(c.duration_ms)}${held ? `, of which held by a fault about ${msText(held)}` : ""}`}
      >
        {held !== undefined && held > 0 && (
          <span className={`${s.timingSeg} ${s.timingHeld}`} style={{ flex: held }} />
        )}
        <span className={s.timingSeg} style={{ flex: Math.max(rest, c.duration_ms * 0.01) }} />
      </div>
      <div className={s.timingLegend}>
        {held !== undefined && held > 0 ? (
          <>
            <span className="c-accent">
              held {msText(held)}
              {delay?.jitter_ms ? ` ± ${delay.jitter_ms} ms` : ""}
            </span>
            <span>proxy and upstream {msText(rest)}</span>
          </>
        ) : (
          <span>{fault ? `fault: ${fault}` : "proxy and upstream, no fault fired"}</span>
        )}
        {c.attempts !== undefined && c.attempts > 1 && <span>{c.attempts} upstream attempts</span>}
      </div>
    </>
  );
}

export function CaptureInspector({
  detail,
  loading,
  error,
  rules,
  onPick,
  picking,
}: {
  detail?: CaptureDetail;
  loading: boolean;
  error?: string;
  rules?: RulesVersion;
  onPick: () => void;
  picking: boolean;
}) {
  const [copied, setCopied] = useState<string>();
  const proxyUrl = useProxyUrl();
  if (error) return <ErrorState title="Could not load this capture">{error}</ErrorState>;
  if (!detail) {
    if (loading) {
      return (
        <div style={{ display: "grid", gap: 12 }} aria-busy="true">
          <Skeleton height={26} width="70%" />
          <Skeleton height={60} />
          <Skeleton height={180} />
        </div>
      );
    }
    return (
      <EmptyState title="No capture selected">
        Pick a row to see its timing, headers and body. Arrow keys move through the table.
      </EmptyState>
    );
  }
  const c = detail;
  const redactedCount = Object.values(c.req_header ?? {})
    .flat()
    .filter((v) => v === REDACTED).length;
  const copy = async (shell: CurlShell) => {
    try {
      await navigator.clipboard.writeText(toCurl(c, proxyUrl, shell));
      setCopied(`${c.id}:${shell}`);
    } catch {
      setCopied(undefined);
    }
  };

  return (
    <div>
      <div className={s.inspHead}>
        <h2 className={s.inspTitle}>
          {c.method} {c.path}
          {c.query ? `?${c.query}` : ""}
        </h2>
        <span
          className={s.inspStatus}
          style={{
            color: `var(--${statusTone(c.status) === "ink" ? "ink" : statusTone(c.status)})`,
          }}
        >
          {statusText(c.status)}
        </span>
      </div>
      <div className={s.inspSub}>
        {c.id} · {clockMs(c.time)} · {c.route}
        {c.replay_of ? ` · replay of ${c.replay_of}` : ""}
      </div>
      {c.error && (
        <p className="c-failed" style={{ margin: "8px 0 0" }}>
          {c.error}
        </p>
      )}

      <Timing c={c} rules={rules} />

      <SectionTitle>
        Request headers
        {redactedCount > 0 && (
          <span className={s.sectionNote}>{redactedCount} redacted at capture</span>
        )}
      </SectionTitle>
      <HeaderList headers={c.req_header} label="Request headers" />
      {c.req_header_truncated && (
        <p className="c-ink3">Some headers were cut by the capture header budget.</p>
      )}

      <SectionTitle>
        Request body <span className={s.sectionNote}>{bytes(c.req_size)}</span>
      </SectionTitle>
      <BodyView
        body={c.req_body}
        encoding={c.req_body_encoding}
        truncated={c.req_truncated}
        size={c.req_size}
        label="Request body"
      />

      <SectionTitle>Response headers</SectionTitle>
      <HeaderList headers={c.resp_header} label="Response headers" />

      <SectionTitle>
        Response body <span className={s.sectionNote}>{bytes(c.resp_size)}</span>
      </SectionTitle>
      <BodyView
        body={c.resp_body}
        encoding={c.resp_body_encoding}
        truncated={c.resp_truncated}
        size={c.resp_size}
        label="Response body"
      />

      <div className={s.inspActions}>
        <ButtonLink href={`/captures/${c.id}`} variant="primary">
          Edit and replay
        </ButtonLink>
        <Button onClick={() => copy("posix")} title="For sh, bash and zsh">
          Copy as curl (bash)
        </Button>
        <Button onClick={() => copy("powershell")} title="For PowerShell on Windows, with curl.exe">
          Copy as curl (PowerShell)
        </Button>
        <Button onClick={onPick} aria-pressed={picking}>
          {picking ? "Cancel diff" : "Diff with…"}
        </Button>
        {copied?.startsWith(`${c.id}:`) && (
          <span className={s.copied} role="status">
            Copied for {copied.endsWith(":powershell") ? "PowerShell" : "bash"}
          </span>
        )}
      </div>
    </div>
  );
}
