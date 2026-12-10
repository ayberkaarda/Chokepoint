"use client";

import { useSearchParams } from "next/navigation";
import { useEffect, useState } from "react";
import { Page } from "@/components/shell/page";
import {
  Actions,
  ButtonLink,
  EmptyState,
  ErrorState,
  PageHeader,
  SectionTitle,
  Skeleton,
} from "@/components/ui/ui";
import { AdminError, getJson, send } from "@/lib/api/client";
import type {
  CaptureDetail,
  DiffResponse,
  ReplayResponse,
  ResponseDiff,
  RulesVersion,
} from "@/lib/api/types";
import { buildEdits, initialState, type EditorState } from "@/lib/captures/edits";
import { header } from "@/lib/captures/stream";
import { clockMs, msText } from "@/lib/format";
import { BodyDiff, DiffChips, HeaderDiff, diffKindText } from "./body-diff";
import { ReplayEditor } from "./replay-editor";
import s from "./replay.module.css";
import { TraceLanes, Waterfall, type LaneInput } from "./trace-lanes";
import { delayFault, useRules } from "./use-rules";

type Load<T> =
  | { kind: "loading" }
  | { kind: "error"; message: string; status?: number }
  | { kind: "ok"; data: T };

function errText(e: unknown): { message: string; status?: number } {
  if (e instanceof AdminError) return { message: e.message, status: e.status };
  return { message: e instanceof Error ? e.message : String(e) };
}

function heldOf(c: CaptureDetail, rules?: RulesVersion): number | undefined {
  const f = header(c.resp_header, "X-Chokepoint-Fault");
  if (!f?.startsWith("delay")) return undefined;
  return delayFault(rules, c.route)?.ms;
}

/** Result of the latest replay, or of the comparison with another capture. */
interface Result {
  label: string;
  note?: string;
  diff: ResponseDiff;
  other?: CaptureDetail;
  otherId: string;
}

export function ReplayView({ id }: { id: string }) {
  const params = useSearchParams();
  const withId = params.get("with") ?? undefined;
  const rules = useRules();
  const [cap, setCap] = useState<Load<CaptureDetail>>({ kind: "loading" });
  const [edit, setEdit] = useState<EditorState>();
  const [result, setResult] = useState<Result>();
  const [compareError, setCompareError] = useState<string>();
  const [busy, setBusy] = useState(false);
  const [problems, setProblems] = useState<string[]>([]);
  const [notes, setNotes] = useState<string[]>([]);
  const [replays, setReplays] = useState(0);

  useEffect(() => {
    let alive = true;
    getJson<CaptureDetail>(`/captures/${id}`).then(
      (a) => {
        if (!alive) return;
        setCap({ kind: "ok", data: a.data });
        setEdit(initialState(a.data));
      },
      (e: unknown) => alive && setCap({ kind: "error", ...errText(e) }),
    );
    return () => {
      alive = false;
    };
  }, [id]);

  // Comparison with another capture (?with=).
  useEffect(() => {
    if (!withId) return;
    let alive = true;
    Promise.all([
      getJson<DiffResponse>(`/captures/${id}/diff/${withId}`),
      getJson<CaptureDetail>(`/captures/${withId}`),
    ]).then(
      ([d, o]) =>
        alive &&
        setResult({
          label: `Capture ${withId.slice(-6)}`,
          note: clockMs(o.data.time),
          diff: d.data.diff,
          other: o.data,
          otherId: withId,
        }),
      (e: unknown) => alive && setCompareError(errText(e).message),
    );
    return () => {
      alive = false;
    };
  }, [id, withId]);

  if (cap.kind === "loading") {
    return (
      <Page inspector={<Skeleton height={400} />}>
        <div style={{ display: "grid", gap: 14 }} aria-busy="true">
          <Skeleton height={60} width="60%" />
          <Skeleton height={220} />
          <Skeleton height={300} />
        </div>
      </Page>
    );
  }
  if (cap.kind === "error") {
    return (
      <Page>
        <PageHeader kicker={`Capture ${id}`} title="Capture not available" />
        {cap.status === 404 ? (
          <EmptyState title="This capture is no longer stored">
            The capture ring keeps only the newest exchanges, and capture may be off. Pick a recent
            one in the explorer.
            <ButtonLink href="/captures">Back to captures</ButtonLink>
          </EmptyState>
        ) : (
          <ErrorState title="Could not load the capture">{cap.message}</ErrorState>
        )}
      </Page>
    );
  }

  const c = cap.data;
  const replay = async () => {
    if (!edit) return;
    setBusy(true);
    setProblems([]);
    setNotes([]);
    try {
      const { data } = await send<ReplayResponse>(
        "POST",
        `/captures/${id}/replay`,
        buildEdits(c, edit),
      );
      const n = replays + 1;
      setReplays(n);
      const note: string[] = [];
      if (data.dropped_headers?.length) {
        note.push(
          `Not sent (redacted at capture, no value typed): ${data.dropped_headers.join(", ")}.`,
        );
      }
      if (data.dropped_query?.length)
        note.push(`Query parameters not sent (redacted): ${data.dropped_query.join(", ")}.`);
      setNotes(note);
      const base = {
        label: `Replay r${n}`,
        note: clockMs(data.entry.time),
        diff: data.diff,
        otherId: data.entry.id,
      };
      setResult(base);
      try {
        const other = await getJson<CaptureDetail>(`/captures/${data.entry.id}`);
        setResult({ ...base, other: other.data });
      } catch {
        setResult({
          ...base,
          other: { ...c, ...data.entry, resp_body: undefined, resp_header: undefined },
        });
      }
    } catch (e) {
      if (e instanceof AdminError) {
        if (e.status === 429) setProblems(["Four replays are already running. Retry in a second."]);
        else if (e.status === 404)
          setProblems([
            "This exchange has left the capture store (the ring keeps only the newest entries), so it can no longer be replayed. Pick a newer capture, or raise CHOKEPOINT_CAPTURE_CAPACITY.",
          ]);
        else setProblems(e.details.length ? e.details : [e.message]);
      } else {
        setProblems([e instanceof Error ? e.message : String(e)]);
      }
    } finally {
      setBusy(false);
    }
  };

  const capturedFault = header(c.resp_header, "X-Chokepoint-Fault");
  const a: LaneInput = { label: "Captured", c, heldMs: heldOf(c, rules) };
  const b: LaneInput | undefined = result?.other
    ? { label: result.label, c: result.other, heldMs: heldOf(result.other, rules) }
    : undefined;
  const otherFault = result?.other
    ? header(result.other.resp_header, "X-Chokepoint-Fault")
    : undefined;

  const title = withId
    ? `${c.method} ${c.path}, compared`
    : result
      ? `${c.method} ${c.path}, replayed${capturedFault && !otherFault ? " without the fault" : ""}`
      : `${c.method} ${c.path}`;
  const context = withId
    ? `Responses of capture ${id} and capture ${withId}.`
    : result
      ? capturedFault && !otherFault
        ? `Same path through the chain; no fault fired on the replay, so ${a.heldMs ? `the ${msText(a.heldMs)} hold disappears` : "the injected answer is gone"}.`
        : `Replayed through the chain with the rules in force; ${msText(c.duration_ms)} captured, ${msText(result.other?.duration_ms)} replayed.`
      : "Edit the request on the right and replay it through the chain; its answer is diffed with the captured one.";

  return (
    <Page
      inspectorLabel="Edit and replay"
      inspector={
        edit && (
          <ReplayEditor
            capture={c}
            state={edit}
            onChange={setEdit}
            onReplay={replay}
            onReset={() => {
              setEdit(initialState(c));
              setProblems([]);
            }}
            busy={busy}
            problems={problems}
            notes={notes}
          />
        )
      }
    >
      <PageHeader
        kicker={`Capture ${c.id}, ${clockMs(c.time)}, route ${c.route}`}
        title={title}
        context={context}
        side={
          <Actions>
            <ButtonLink href={`/captures?id=${c.id}`}>Back to captures</ButtonLink>
          </Actions>
        }
      />

      <TraceLanes a={a} b={b} />
      <Waterfall lanes={b ? [a, b] : [a]} />

      {compareError && (
        <ErrorState title="Could not compare the two captures">{compareError}</ErrorState>
      )}

      {result ? (
        <>
          <div className={s.diffHead}>
            <h2 className={s.diffTitle}>Response diff</h2>
            <DiffChips diff={result.diff} />
            <span className={s.diffKind}>{diffKindText(result.diff)}</span>
          </div>
          <BodyDiff
            diff={result.diff}
            from={{
              title: "Captured",
              note: `${clockMs(c.time)}${capturedFault ? `, ${capturedFault} fault` : ""}`,
              c,
            }}
            to={
              result.other ? { title: result.label, note: result.note, c: result.other } : undefined
            }
          />
          <SectionTitle
            aside={
              result.diff.headers?.length
                ? result.diff.headers.length === 1
                  ? "1 header differs"
                  : `${result.diff.headers.length} headers differ`
                : undefined
            }
          >
            Header diff
          </SectionTitle>
          <HeaderDiff diff={result.diff} fromTitle="Captured" toTitle={result.label} />
        </>
      ) : (
        !withId && (
          <EmptyState title="No replay yet">
            Replay the request (as captured or edited) to see its response diffed against the
            captured one, line by line.
          </EmptyState>
        )
      )}
    </Page>
  );
}
