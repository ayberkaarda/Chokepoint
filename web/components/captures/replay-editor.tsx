"use client";

import { useRef, useState } from "react";
import { CloseIcon } from "@/components/ui/icons";
import { Button, InspectorHead, SectionTitle } from "@/components/ui/ui";
import type { CaptureDetail } from "@/lib/api/types";
import {
  buildEdits,
  changedLines,
  displayBody,
  editCount,
  type EditorState,
} from "@/lib/captures/edits";
import s from "./replay.module.css";

const METHODS = ["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"];

export function ReplayEditor({
  capture,
  state,
  onChange,
  onReplay,
  onReset,
  busy,
  problems,
  notes,
}: {
  capture: CaptureDetail;
  state: EditorState;
  onChange: (st: EditorState) => void;
  onReplay: () => void;
  onReset: () => void;
  busy: boolean;
  problems: string[];
  notes: string[];
}) {
  const [newName, setNewName] = useState("");
  const [newValue, setNewValue] = useState("");
  const gutterRef = useRef<HTMLDivElement>(null);
  const edits = buildEdits(capture, state);
  const n = editCount(edits);
  const original = displayBody(capture);
  const changed = changedLines(original, state.body);
  const lines = Math.max(1, state.body.split("\n").length);
  const binary = capture.req_body_encoding === "base64";
  const blocked = Boolean(capture.req_header_truncated);

  const setHeader = (i: number, patch: Partial<EditorState["headers"][number]>) =>
    onChange({
      ...state,
      headers: state.headers.map((h, j) => (j === i ? { ...h, ...patch } : h)),
    });

  const addHeader = () => {
    const name = newName.trim();
    if (!name) return;
    onChange({
      ...state,
      headers: [...state.headers, { name, value: newValue, redacted: false, removed: false }],
    });
    setNewName("");
    setNewValue("");
  };

  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        onReplay();
      }}
      aria-label="Edit and replay"
    >
      <InspectorHead kicker="Edit and replay" title="Request" />

      <div className={s.row2} style={{ marginTop: 14 }}>
        <label className={s.field}>
          <span className={s.fieldLabel}>Method</span>
          <select
            className={s.input}
            value={state.method}
            onChange={(e) => onChange({ ...state, method: e.target.value })}
          >
            {METHODS.map((m) => (
              <option key={m}>{m}</option>
            ))}
          </select>
        </label>
        <label className={s.field}>
          <span className={s.fieldLabel}>Path</span>
          <input
            className={s.input}
            value={state.path}
            onChange={(e) => onChange({ ...state, path: e.target.value })}
            spellCheck={false}
          />
        </label>
      </div>
      <label className={s.field} style={{ marginTop: 8 }}>
        <span className={s.fieldLabel}>Query</span>
        <input
          className={s.input}
          value={state.query}
          placeholder="none"
          onChange={(e) => onChange({ ...state, query: e.target.value })}
          spellCheck={false}
        />
      </label>

      <SectionTitle>Headers</SectionTitle>
      <div className={s.hdrRows}>
        {state.headers.map((h, i) => (
          <div key={`${h.name}-${i}`} style={{ display: "contents" }}>
            <label htmlFor={`hdr-${i}`} className={s.hdrName}>
              {h.name}
            </label>
            <input
              id={`hdr-${i}`}
              className={[s.input, h.redacted && s.inputRedacted, h.removed && s.inputRemoved]
                .filter(Boolean)
                .join(" ")}
              value={h.value}
              placeholder={h.redacted ? "redacted, type to send" : undefined}
              disabled={h.removed}
              onChange={(e) => setHeader(i, { value: e.target.value })}
              spellCheck={false}
              autoComplete="off"
            />
            <button
              type="button"
              className={s.iconBtn}
              aria-label={h.removed ? `Keep header ${h.name}` : `Remove header ${h.name}`}
              aria-pressed={h.removed}
              onClick={() =>
                h.original === undefined
                  ? onChange({ ...state, headers: state.headers.filter((_, j) => j !== i) })
                  : setHeader(i, { removed: !h.removed })
              }
            >
              <CloseIcon />
            </button>
          </div>
        ))}
      </div>
      <div className={s.addRow}>
        <input
          className={s.input}
          placeholder="Header"
          aria-label="New header name"
          value={newName}
          onChange={(e) => setNewName(e.target.value)}
          spellCheck={false}
        />
        <input
          className={s.input}
          placeholder="value"
          aria-label="New header value"
          value={newValue}
          onChange={(e) => setNewValue(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              addHeader();
            }
          }}
          spellCheck={false}
        />
        <button type="button" className={s.iconBtn} aria-label="Add header" onClick={addHeader}>
          +
        </button>
      </div>

      <div className={s.bodyHead}>
        <label htmlFor="replay-body" className={s.fieldLabel}>
          Body{parseKind(state.body)}
        </label>
        {changed.size > 0 && (
          <span className="c-accent" style={{ fontSize: 12 }}>
            {changed.size} line{changed.size === 1 ? "" : "s"} edited
          </span>
        )}
      </div>
      {binary ? (
        <p className="c-ink2">
          The captured body is binary; replay sends it unchanged unless you type a new one.
        </p>
      ) : null}
      <div className={s.bodyEditor}>
        <div ref={gutterRef} className={s.gutter} aria-hidden="true">
          {Array.from({ length: lines }, (_, i) => (
            <span key={i} className={changed.has(i + 1) ? s.gutterChanged : undefined}>
              {i + 1}
            </span>
          ))}
        </div>
        <textarea
          id="replay-body"
          className={s.textarea}
          value={state.body}
          rows={Math.min(16, Math.max(6, lines))}
          onChange={(e) => onChange({ ...state, body: e.target.value })}
          onScroll={(e) => {
            if (gutterRef.current) gutterRef.current.scrollTop = e.currentTarget.scrollTop;
          }}
          spellCheck={false}
          wrap="off"
        />
      </div>
      {capture.req_truncated && (
        <p className="c-waiting" style={{ fontSize: 13 }}>
          The stored body is incomplete, so the body above is sent as the replacement.
        </p>
      )}

      <p className="c-ink3" style={{ fontSize: 13, marginTop: 14 }}>
        The replay runs through the whole chain with the rules in force: limits, breaker and faults
        apply as to live traffic.
      </p>

      {problems.length > 0 && (
        <ul className={s.problems} role="alert">
          {problems.map((p) => (
            <li key={p}>{p}</li>
          ))}
        </ul>
      )}
      {notes.length > 0 && (
        <div className={s.notes} role="status">
          {notes.map((p) => (
            <p key={p} style={{ margin: "2px 0" }}>
              {p}
            </p>
          ))}
        </div>
      )}

      <div className={s.editActions}>
        <Button type="submit" variant="primary" disabled={busy || blocked}>
          {busy ? "Replaying…" : "Replay request"}
        </Button>
        <Button onClick={onReset} disabled={n === 0 && !problems.length}>
          Reset edits
        </Button>
        <span className="c-ink3" style={{ fontSize: 13 }}>
          {n === 0 ? "as captured" : `${n} edit${n === 1 ? "" : "s"}`}
        </span>
      </div>
      {blocked && (
        <p className="c-failed" style={{ fontSize: 13 }}>
          The captured request line or headers were cut by the capture budget, so it cannot be
          replayed.
        </p>
      )}
    </form>
  );
}

function parseKind(body: string): string {
  if (!body.trim()) return "";
  try {
    JSON.parse(body);
    return ", JSON";
  } catch {
    return ", text";
  }
}
