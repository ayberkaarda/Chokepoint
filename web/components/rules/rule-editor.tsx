"use client";

import { NOTE_HEADER, NOTE_MAX_BYTES, decodeNote, encodeNote, noteBytes } from "@/lib/rules/note";
import { useSearchParams } from "next/navigation";
import { useCallback, useEffect, useMemo, useState } from "react";
import { Page } from "@/components/shell/page";
import { Button, EmptyState, ErrorState, PageHeader, Skeleton } from "@/components/ui/ui";
import { AdminError, getJson, send } from "@/lib/api/client";
import type { RuleSet, RulesVersion, StatsResponse, VersionsResponse } from "@/lib/api/types";
import { ago, hhmm } from "@/lib/format";
import { unifiedDiff } from "@/lib/rules/diff";
import { convert, parseRules, routeBlocks, type Format } from "@/lib/rules/document";
import { expectedEffects } from "@/lib/rules/effect";
import { useSchema, useValidation } from "@/lib/rules/use-validation";
import { CodeEditor } from "./code-editor";
import { DiffView } from "./diff-view";
import { EffectFlow } from "./effect-flow";
import { ApplyPanel, type Outcome } from "./apply-panel";
import { VersionRail } from "./version-rail";
import s from "./rules.module.css";

const EDITOR_HEIGHT = 418; // 18 lines of 22 px plus padding

interface LiveDoc {
  version: number;
  created_at: string;
  source: string;
  note?: string;
  rules: RuleSet;
}

export function RuleEditor() {
  const params = useSearchParams();
  const routeParam = params?.get("route") ?? undefined;
  const { schema, source: schemaSource } = useSchema();

  const [live, setLive] = useState<LiveDoc | null>(null);
  const [versions, setVersions] = useState<RulesVersion[]>([]);
  const [loadError, setLoadError] = useState<string>();
  const [format, setFormat] = useState<Format>("yaml");
  const [draft, setDraft] = useState<string | null>(null);
  const [base, setBase] = useState<number>();
  const [selected, setSelected] = useState<number>();
  const [old, setOld] = useState<{ version: number; rules: RuleSet; meta: RulesVersion }>();
  const [rates, setRates] = useState<Record<string, number>>({});
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState<"apply" | "rollback" | null>(null);
  const [outcome, setOutcome] = useState<Outcome>();
  const [reveal, setReveal] = useState<{ line: number }>();

  const refresh = useCallback(async () => {
    try {
      const [r, v] = await Promise.all([
        getJson<RulesVersion>("/rules"),
        getJson<VersionsResponse>("/rules/versions"),
      ]);
      const doc = r.data;
      setLive({
        version: doc.version,
        created_at: doc.created_at,
        source: doc.source,
        note: decodeNote(doc.note),
        rules: doc.rules ?? { routes: [] },
      });
      setVersions(v.data.versions.map((x) => ({ ...x, note: decodeNote(x.note) })));
      setLoadError(undefined);
      return doc.version;
    } catch (e) {
      setLoadError(e instanceof Error ? e.message : String(e));
      return undefined;
    }
  }, []);

  useEffect(() => {
    const first = setTimeout(() => void refresh(), 0);
    return () => clearTimeout(first);
  }, [refresh]);

  // Request rates for the expected effect, refreshed every 10 s.
  useEffect(() => {
    let alive = true;
    const load = async () => {
      try {
        const { data } = await getJson<StatsResponse>("/stats", { window: "1m" });
        if (alive) setRates(Object.fromEntries(data.routes.map((r) => [r.route, r.rps])));
      } catch {
        // effects then read 0 rps
      }
    };
    const first = setTimeout(load, 0);
    const id = setInterval(load, 10_000);
    return () => {
      alive = false;
      clearTimeout(first);
      clearInterval(id);
    };
  }, []);

  // An old version opened from the rail.
  useEffect(() => {
    if (selected === undefined) return;
    let alive = true;
    getJson<RulesVersion>(`/rules/versions/${selected}`).then(
      ({ data }) => {
        if (alive) setOld({ version: selected, rules: data.rules ?? { routes: [] }, meta: data });
      },
      (e) => {
        if (alive) setOutcome({ kind: "error", message: `v${selected}: ${(e as Error).message}` });
      },
    );
    return () => {
      alive = false;
    };
  }, [selected]);

  const liveText = useMemo(() => (live ? convert(live.rules, format) : ""), [live, format]);
  const viewing = selected !== undefined && old?.version === selected ? old : undefined;
  const oldText = useMemo(() => (viewing ? convert(viewing.rules, format) : ""), [viewing, format]);
  const text = draft ?? liveText;
  const dirty = draft !== null && draft !== liveText;
  const validation = useValidation(text, schema);
  const shown = viewing ? oldText : text;
  // The version field is ignored on write, so it never counts as a change.
  const diff = useMemo(
    () => unifiedDiff(liveText, sameVersion(shown, liveText)),
    [liveText, shown],
  );
  const current = live?.version ?? 0;
  const baseVersion = dirty ? (base ?? current) : current;
  const draftValue = validation.parsed.value as RuleSet | undefined;
  const effects = useMemo(
    () => expectedEffects(live?.rules, viewing ? viewing.rules : draftValue, rates),
    [live, viewing, draftValue, rates],
  );
  const flowEffect = effects.find((e) => e.live || e.draft);

  // Reveal ?route=/orders once the document is there.
  const routeLine = useMemo(() => {
    if (!routeParam || !liveText) return undefined;
    return routeBlocks(parseRules(liveText)).find((b) => b.label === routeParam)?.startLine;
  }, [routeParam, liveText]);
  useEffect(() => {
    if (routeLine === undefined) return;
    const t = setTimeout(() => setReveal({ line: routeLine }), 0);
    return () => clearTimeout(t);
  }, [routeLine]);

  const onEdit = (v: string) => {
    if (viewing) return;
    if (v === liveText) {
      setDraft(null);
      return;
    }
    if (draft === null) setBase(current);
    setDraft(v);
    setOutcome(undefined);
  };

  const switchFormat = (next: Format) => {
    if (next === format) return;
    if (dirty) {
      if (validation.parsed.value === undefined) return;
      setDraft(convert(validation.parsed.value, next));
    } else {
      setDraft(null);
    }
    setFormat(next);
  };

  const formatDraft = () => {
    if (validation.parsed.value === undefined) return;
    const next = convert(validation.parsed.value, format);
    setDraft(next === liveText ? null : next);
  };

  const discard = () => {
    setDraft(null);
    setBase(undefined);
    setOutcome(undefined);
  };

  const apply = async () => {
    if (!dirty || validation.parsed.value === undefined) return;
    if (noteBytes(note.trim()) > NOTE_MAX_BYTES) return;
    setBusy("apply");
    setOutcome(undefined);
    try {
      const headers: Record<string, string> = { "If-Match": `"${baseVersion}"` };
      const n = note.trim();
      if (n) headers[NOTE_HEADER] = encodeNote(n);
      const { data } = await send<RulesVersion>("PUT", "/rules", validation.parsed.value, headers);
      setDraft(null);
      setBase(undefined);
      setNote("");
      await refresh();
      setOutcome({ kind: "applied", version: data.version, from: baseVersion });
    } catch (e) {
      setOutcome(toOutcome(e));
    } finally {
      setBusy(null);
    }
  };

  const rollback = async (target: number) => {
    setBusy("rollback");
    setOutcome(undefined);
    try {
      const { data } = await send<RulesVersion>(
        "POST",
        `/rules/rollback/${target}`,
        {},
        {
          "If-Match": `"${current}"`,
        },
      );
      setSelected(undefined);
      await refresh();
      setOutcome({ kind: "rolledBack", version: data.version, target });
    } catch (e) {
      setOutcome(toOutcome(e));
    } finally {
      setBusy(null);
    }
  };

  const rebase = async () => {
    const v = await refresh();
    if (v !== undefined) {
      setBase(v);
      // The version field is ignored on write; keep it in step so it is not a diff line.
      setDraft((d) =>
        d === null
          ? d
          : d
              .replace(/^version:\s*\d+/m, `version: ${v}`)
              .replace(/^(\s*)"version":\s*\d+/m, `$1"version": ${v}`),
      );
    }
    setOutcome(undefined);
  };

  if (loadError && !live) {
    return (
      <Page>
        <PageHeader kicker="Rules" title="Rules" />
        <ErrorState title="The admin API did not answer">
          <span>{loadError}. The rules cannot be loaded until the proxy is reachable.</span>
          <Button onClick={() => void refresh()}>Try again</Button>
        </ErrorState>
      </Page>
    );
  }

  if (!live) {
    return (
      <Page inspector={<Skeleton height={320} />} inspectorLabel="Apply">
        <PageHeader kicker="Rules" title="Loading rules" context="Reading the rule set in force." />
        <Skeleton height={92} />
        <div style={{ height: 30 }} />
        <Skeleton height={EDITOR_HEIGHT + 14} />
      </Page>
    );
  }

  const sorted = [...versions].sort((a, b) => b.version - a.version);
  const previous = sorted.find((v) => v.version < current)?.version;
  const fileName = format === "yaml" ? "rules.yaml" : "rules.json";
  const title = viewing
    ? `Version v${viewing.version}`
    : dirty
      ? `Draft v${current + 1}`
      : `Rules v${current}`;
  const context = viewing
    ? `Read-only view of v${viewing.version} (${viewing.meta.source}${
        viewing.meta.note ? `, ${viewing.meta.note}` : ""
      }). Its diff against live v${current} is below.`
    : dirty
      ? `Edited against live v${baseVersion}. Applying swaps the config pointer atomically; requests in flight finish on v${baseVersion}.`
      : `Live since ${hhmm(live.created_at)} (${ago(live.created_at)}). Edit below to start draft v${current + 1}.`;
  const problemCount = validation.all.length;

  return (
    <Page
      inspectorLabel="Apply"
      inspector={
        <ApplyPanel
          current={current}
          baseVersion={baseVersion}
          dirty={dirty}
          viewing={viewing ? { version: viewing.version, meta: viewing.meta } : undefined}
          previous={previous}
          validation={validation}
          schemaSource={schemaSource}
          liveRules={live.rules}
          effects={effects}
          note={note}
          onNote={setNote}
          busy={busy}
          outcome={outcome}
          onApply={() => void apply()}
          onRollback={(n) => void rollback(n)}
          onRebase={() => void rebase()}
          onCloseVersion={() => setSelected(undefined)}
          format={format}
        />
      }
    >
      <PageHeader
        kicker="Rules"
        title={title}
        context={context}
        side={
          <div style={{ display: "flex", gap: 12 }}>
            <Button onClick={discard} disabled={!dirty}>
              Discard draft
            </Button>
            <Button
              onClick={formatDraft}
              disabled={!!viewing || validation.parsed.value === undefined}
            >
              Format
            </Button>
          </div>
        }
      />

      <VersionRail
        versions={versions}
        current={current}
        draft={dirty ? current + 1 : undefined}
        selected={selected}
        onSelect={(v) => {
          setSelected(v);
          if (v === undefined) setOld(undefined);
        }}
      />

      <section aria-labelledby="editor-title">
        <div className={s.sectionHead}>
          <h2 className={s.sectionTitle} id="editor-title">
            {viewing ? `v${viewing.version}, ${fileName}` : fileName}
          </h2>
          <span className={s.formatToggle} role="group" aria-label="Document format">
            <button
              type="button"
              aria-pressed={format === "yaml"}
              onClick={() => switchFormat("yaml")}
              disabled={dirty && validation.parsed.value === undefined}
            >
              YAML
            </button>
            <span aria-hidden="true">·</span>
            <button
              type="button"
              aria-pressed={format === "json"}
              onClick={() => switchFormat("json")}
              disabled={dirty && validation.parsed.value === undefined}
            >
              JSON
            </button>
          </span>
        </div>
        <div className={s.editorFrame}>
          <CodeEditor
            value={shown}
            onChange={onEdit}
            language={format}
            readOnly={!!viewing}
            problems={viewing ? [] : validation.all}
            changedLines={diff.changedLines}
            reveal={reveal}
            height={EDITOR_HEIGHT}
            ariaLabel={
              viewing
                ? `Rules v${viewing.version}, read only`
                : `Rules draft, ${format.toUpperCase()}`
            }
            schema={schema}
          />
        </div>
        {!viewing && (
          <>
            <p className="sr-only" role="status">
              {problemCount === 0 ? "No problems found" : `${problemCount} problems found`}
            </p>
            {problemCount > 0 && (
              <ul className={s.problems} aria-label="Problems">
                {validation.all.slice(0, 8).map((p, i) => (
                  <li key={i}>
                    <span className={s.problemLine}>
                      <button type="button" onClick={() => setReveal({ line: p.range.startLine })}>
                        line {p.range.startLine}
                      </button>
                    </span>
                    <span className={s.problemText}>{p.message}</span>
                  </li>
                ))}
                {problemCount > 8 && <li className="c-ink3">…and {problemCount - 8} more</li>}
              </ul>
            )}
          </>
        )}
      </section>

      <div className={s.lower}>
        <div className={s.lowerDiff}>
          <DiffView diff={diff} against={`live v${current}`} />
        </div>
        <section className={s.lowerEffect} aria-labelledby="effect-title">
          <div className={s.sectionHead}>
            <h2 className={s.sectionTitle} id="effect-title">
              Expected effect{flowEffect ? ` on ${flowEffect.route}` : ""}
            </h2>
            <span className={s.sectionAside}>last 60 s of traffic</span>
          </div>
          {flowEffect ? (
            <EffectFlow
              effect={flowEffect}
              liveVersion={current}
              draftVersion={viewing ? viewing.version : current + 1}
            />
          ) : (
            <EmptyState title={dirty || viewing ? "No fault changes" : "Nothing to compare yet"}>
              <span>
                {dirty || viewing
                  ? "The draft does not change any route's faults; settings changes are listed on the right."
                  : "Change a route's faults to see what they would hold or answer at the current rate."}
              </span>
            </EmptyState>
          )}
        </section>
      </div>
    </Page>
  );
}

const VERSION_LINE = /^(\s*)("?version"?:\s*)(\d+)/m;

/** `text` with its top-level version number replaced by the one in `like`. */
export function sameVersion(text: string, like: string): string {
  const v = VERSION_LINE.exec(like)?.[3];
  return v === undefined ? text : text.replace(VERSION_LINE, `$1$2${v}`);
}

function toOutcome(e: unknown): Outcome {
  if (e instanceof AdminError) {
    if (e.status === 409) {
      const m = /"?(\d+)"?/.exec(e.etag ?? "");
      return { kind: "conflict", current: m ? Number(m[1]) : undefined };
    }
    return { kind: "error", message: e.message, details: e.details, status: e.status };
  }
  return { kind: "error", message: e instanceof Error ? e.message : String(e) };
}
