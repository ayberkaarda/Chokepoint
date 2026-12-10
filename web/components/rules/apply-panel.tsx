"use client";

import { NOTE_MAX_BYTES, noteBytes } from "@/lib/rules/note";
import { Button, InspectorHead, Row, SectionTitle } from "@/components/ui/ui";
import type { RuleSet, RulesVersion } from "@/lib/api/types";
import { hhmm } from "@/lib/format";
import type { Format } from "@/lib/rules/document";
import type { RouteEffect } from "@/lib/rules/effect";
import type { Validation } from "@/lib/rules/use-validation";
import { summarize } from "@/lib/rules/validate";
import s from "./rules.module.css";

export type Outcome =
  | { kind: "applied"; version: number; from: number }
  | { kind: "rolledBack"; version: number; target: number }
  | { kind: "conflict"; current?: number }
  | { kind: "error"; message: string; details?: string[]; status?: number };

type Tone = "ok" | "waiting" | "failed" | "idle";

export interface Check {
  tone: Tone;
  text: string;
}

function seconds(d: string | undefined): number | undefined {
  if (!d) return undefined;
  let total = 0;
  for (const m of d.matchAll(/([0-9.]+)(ns|us|µs|μs|ms|s|m|h)/g)) {
    const v = Number(m[1]);
    const unit = m[2];
    total +=
      unit === "h"
        ? v * 3600
        : unit === "m"
          ? v * 60
          : unit === "s"
            ? v
            : unit === "ms"
              ? v / 1000
              : v / 1e6;
  }
  return total;
}

/** The sentences under "Checks": syntax, schema, the engine's answer, and notable changes. */
export function buildChecks(
  v: Validation,
  format: Format,
  schemaSource: "engine" | "bundled",
  live: RuleSet | undefined,
): Check[] {
  const out: Check[] = [];
  const parse = v.problems.filter((p) => p.source === "parse");
  const schema = v.problems.filter((p) => p.source === "schema");
  if (parse.length) {
    out.push({
      tone: "failed",
      text: `Does not parse as ${format.toUpperCase()}: ${parse[0]!.message}`,
    });
    out.push({ tone: "idle", text: "The proxy is asked once the text parses" });
    return out;
  }
  out.push(
    schema.length
      ? {
          tone: "failed",
          text: `${schema.length} ${schema.length === 1 ? "problem" : "problems"} against the rules schema`,
        }
      : {
          tone: "ok",
          text: `Parses against the rules schema${schemaSource === "engine" ? " served by the proxy" : ""}`,
        },
  );
  const sum = summarize(v.parsed.value);
  switch (v.server) {
    case "valid": {
      const n = v.serverSummary?.routes ?? sum?.routes ?? 0;
      out.push({
        tone: "ok",
        text: `${n} ${n === 1 ? "route compiles" : "routes compile"}; the proxy accepts the rule set`,
      });
      break;
    }
    case "invalid": {
      const n = v.all.filter((p) => p.source === "server").length;
      out.push({
        tone: "failed",
        text: `The proxy refuses it: ${n || "some"} ${n === 1 ? "problem" : "problems"}, marked in the editor`,
      });
      break;
    }
    case "unreachable":
      out.push({
        tone: "waiting",
        text: `The proxy could not check it (${v.serverError ?? "no answer"})`,
      });
      break;
    case "pending":
      out.push({ tone: "idle", text: "Checking with the proxy…" });
      break;
    default:
      break;
  }
  if (sum && sum.upstreams.length) {
    out.push(
      sum.missingUpstreams.length
        ? {
            tone: "failed",
            text:
              sum.missingUpstreams.length === 1
                ? `Upstream ${sum.missingUpstreams[0]} is not defined`
                : `Upstreams ${sum.missingUpstreams.join(", ")} are not defined`,
          }
        : {
            tone: "ok",
            text:
              sum.upstreams.length === 1
                ? `Upstream ${sum.upstreams[0]} exists`
                : `Upstreams ${sum.upstreams.join(", ")} exist`,
          },
    );
  }
  if (sum && sum.faultProbabilities.length) {
    const ok = sum.faultProbabilities.every((p) => p >= 0 && p <= 1);
    out.push({
      tone: ok ? "ok" : "failed",
      text: `Fault ${sum.faultProbabilities.length === 1 ? "probability" : "probabilities"} ${[
        ...new Set(sum.faultProbabilities),
      ]
        .slice(0, 4)
        .join(", ")} ${ok ? "within 0 to 1" : "outside 0 to 1"}`,
    });
  }
  // Breakers that stay open longer before the first probe.
  const draft = v.parsed.value as RuleSet | undefined;
  for (const r of draft?.routes ?? []) {
    const prefix = r?.match?.path_prefix;
    const before = live?.routes.find((x) => x.match?.path_prefix === prefix)?.breaker?.open_for;
    const a = seconds(before);
    const b = seconds(r?.breaker?.open_for);
    if (prefix && a && b && b > a) {
      out.push({
        tone: "waiting",
        text: `${prefix} open_for ${r.breaker!.open_for} ${b >= a * 2 && b < a * 2.01 ? "doubles" : "lengthens"} the time to the first probe`,
      });
    }
  }
  return out;
}

const DOT: Record<Tone, string> = {
  ok: s.dotOk ?? "",
  waiting: s.dotWaiting ?? "",
  failed: s.dotFailed ?? "",
  idle: s.dotIdle ?? "",
};

export interface ApplyPanelProps {
  current: number;
  baseVersion: number;
  dirty: boolean;
  viewing?: { version: number; meta: RulesVersion };
  previous?: number;
  validation: Validation;
  schemaSource: "engine" | "bundled";
  liveRules: RuleSet;
  effects: RouteEffect[];
  note: string;
  onNote: (v: string) => void;
  busy: "apply" | "rollback" | null;
  outcome?: Outcome;
  onApply: () => void;
  onRollback: (version: number) => void;
  onRebase: () => void;
  onCloseVersion: () => void;
  format: Format;
}

export function ApplyPanel(p: ApplyPanelProps) {
  const next = p.current + 1;
  const checks = p.viewing ? [] : buildChecks(p.validation, p.format, p.schemaSource, p.liveRules);
  const blocked =
    !p.dirty ||
    p.validation.all.length > 0 ||
    p.validation.server === "pending" ||
    p.validation.server === "skipped" ||
    p.busy !== null ||
    noteBytes(p.note) > NOTE_MAX_BYTES;
  const noteUsed = noteBytes(p.note);
  const rows = p.effects.flatMap((e) => e.rows);

  return (
    <div>
      {p.viewing ? (
        <>
          <InspectorHead kicker="Version" title={`v${p.viewing.version}`} />
          <p className={s.lead}>
            Applied {hhmm(p.viewing.meta.created_at)} from {p.viewing.meta.source}
            {p.viewing.meta.note ? ` (${p.viewing.meta.note})` : ""}. Rolling back applies these
            rules again as a new version v{next}, swapped in atomically; requests in flight finish
            on v{p.current}.
          </p>
          <div className={s.buttons}>
            <Button
              variant="primary"
              onClick={() => p.onRollback(p.viewing!.version)}
              disabled={p.busy !== null}
            >
              {p.busy === "rollback" ? "Rolling back…" : `Roll back to v${p.viewing.version}`}
            </Button>
            <Button onClick={p.onCloseVersion}>Back to the draft</Button>
          </div>
        </>
      ) : (
        <>
          <InspectorHead
            kicker="Apply"
            title={p.dirty ? `v${p.baseVersion} → v${next}` : `v${p.current} live`}
          />
          <p className={s.lead}>
            The new config is compiled, then swapped in one pointer write. Nothing restarts;
            in-flight requests keep v{p.dirty ? p.baseVersion : p.current}.
          </p>
          <div className={s.buttons}>
            <Button
              variant="primary"
              onClick={p.onApply}
              disabled={blocked}
              aria-describedby="apply-why"
            >
              {p.busy === "apply" ? "Applying…" : `Apply v${next}`}
            </Button>
            {p.previous !== undefined && (
              <Button onClick={() => p.onRollback(p.previous!)} disabled={p.busy !== null}>
                Roll back to v{p.previous}
              </Button>
            )}
          </div>
          <span id="apply-why" className="sr-only">
            {!p.dirty
              ? "No changes to apply"
              : p.validation.all.length > 0
                ? "Fix the problems first"
                : p.validation.server === "pending"
                  ? "Waiting for the proxy's check"
                  : ""}
          </span>
          {p.dirty && (
            <label className={s.note}>
              Note stored with the version (optional)
              <input
                className={s.noteInput}
                value={p.note}
                onChange={(e) => p.onNote(e.target.value)}
                placeholder="halve the delay on /orders"
                aria-invalid={noteUsed > NOTE_MAX_BYTES}
                aria-describedby="note-size"
              />
            </label>
          )}
          {p.dirty && (
            <p
              id="note-size"
              className={s.footnote}
              style={{
                marginTop: 4,
                color: noteUsed > NOTE_MAX_BYTES ? "var(--failed)" : undefined,
              }}
              role={noteUsed > NOTE_MAX_BYTES ? "alert" : undefined}
            >
              {noteUsed > NOTE_MAX_BYTES
                ? `The note takes ${noteUsed} of ${NOTE_MAX_BYTES} bytes; shorten it to apply.`
                : `${noteUsed} of ${NOTE_MAX_BYTES} bytes${noteUsed && !/^[\x20-\x7e]*$/.test(p.note.trim()) ? ", sent UTF-8 encoded" : ""}`}
            </p>
          )}
        </>
      )}

      {p.outcome && <OutcomeBox outcome={p.outcome} onRebase={p.onRebase} />}

      {!p.viewing && (
        <>
          <SectionTitle>Checks</SectionTitle>
          <ul className={s.checks} aria-live="polite">
            {checks.map((c, i) => (
              <li key={i} className={s.check}>
                <span className={`${s.dot} ${DOT[c.tone]}`} aria-hidden="true" />
                <span>
                  <span className="sr-only">{c.tone === "idle" ? "pending" : c.tone}: </span>
                  {c.text}
                </span>
              </li>
            ))}
          </ul>
        </>
      )}

      <SectionTitle>Expected effect</SectionTitle>
      {rows.length === 0 ? (
        <p className={s.footnote} style={{ marginTop: 0 }}>
          {p.dirty || p.viewing
            ? "No route policy changes."
            : "Edit the rules to see the effect on live traffic."}
        </p>
      ) : (
        rows.map((r, i) => (
          <Row key={i} label={r.label}>
            {r.from} → {r.to}
          </Row>
        ))
      )}
      {rows.some((r) => r.fromRps !== undefined) && (
        <p className={s.footnote}>
          Estimated from each route&apos;s request rate over the last 60 s and the fault
          probabilities, drawn in rule order.
        </p>
      )}
    </div>
  );
}

function OutcomeBox({ outcome, onRebase }: { outcome: Outcome; onRebase: () => void }) {
  switch (outcome.kind) {
    case "applied":
      return (
        <div className={`${s.alert} ${s.alertOk}`} role="status">
          <p style={{ margin: 0 }}>
            Applied: v{outcome.version} is live (was v{outcome.from}).
          </p>
        </div>
      );
    case "rolledBack":
      return (
        <div className={`${s.alert} ${s.alertOk}`} role="status">
          <p style={{ margin: 0 }}>
            Rolled back: v{outcome.version} carries the rules of v{outcome.target}.
          </p>
        </div>
      );
    case "conflict":
      return (
        <div className={s.alert} role="alert">
          <p>
            The rules changed{outcome.current ? ` to v${outcome.current}` : ""} since this draft
            started, so nothing was applied. Reload live to compare, then apply again.
          </p>
          <Button small onClick={onRebase}>
            Reload live, keep my draft
          </Button>
        </div>
      );
    case "error":
      return (
        <div className={s.alert} role="alert">
          <p>
            {outcome.status ? `${outcome.status}: ` : ""}
            {outcome.message}
          </p>
          {outcome.details && outcome.details.length > 0 && (
            <ul className={s.details}>
              {outcome.details.map((d, i) => (
                <li key={i}>{d}</li>
              ))}
            </ul>
          )}
        </div>
      );
  }
}
