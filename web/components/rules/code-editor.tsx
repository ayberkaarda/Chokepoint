"use client";

import dynamic from "next/dynamic";
import { Component, useMemo, type ReactNode } from "react";
import type { JsonSchema } from "@/lib/rules/schema";
import type { Problem } from "@/lib/rules/validate";
import s from "./rules.module.css";

export interface CodeEditorProps {
  value: string;
  onChange: (value: string) => void;
  language: "yaml" | "json";
  readOnly?: boolean;
  problems: Problem[];
  changedLines: number[];
  /** Scrolls a line into view when the object changes. */
  reveal?: { line: number };
  height: number;
  ariaLabel: string;
  schema?: JsonSchema;
}

const Monaco = dynamic(() => import("./monaco-editor"), {
  ssr: false,
  loading: () => <div className={s.editorSkeleton} aria-hidden="true" />,
});

/**
 * A plain text area with line numbers: used when Monaco cannot load (and in
 * tests, where there is no layout engine). Problems are listed by line.
 */
export function TextEditor({
  value,
  onChange,
  readOnly,
  problems,
  changedLines,
  height,
  ariaLabel,
}: CodeEditorProps) {
  const lines = useMemo(() => value.split("\n").length, [value]);
  const changed = useMemo(() => new Set(changedLines), [changedLines]);
  const bad = useMemo(() => new Set(problems.map((p) => p.range.startLine)), [problems]);
  return (
    <div className={s.textEditor} style={{ height }}>
      <div className={s.gutter} aria-hidden="true">
        {Array.from({ length: lines }, (_, i) => (
          <div
            key={i}
            className={
              changed.has(i + 1) ? s.gutterChanged : bad.has(i + 1) ? s.gutterBad : undefined
            }
          >
            {i + 1}
          </div>
        ))}
      </div>
      <textarea
        className={s.textArea}
        value={value}
        onChange={(e) => onChange(e.target.value)}
        readOnly={readOnly}
        spellCheck={false}
        aria-label={ariaLabel}
        aria-invalid={problems.length > 0}
      />
    </div>
  );
}

class Fallback extends Component<
  { children: ReactNode; fallback: ReactNode },
  { failed: boolean }
> {
  state = { failed: false };
  static getDerivedStateFromError() {
    return { failed: true };
  }
  render() {
    return this.state.failed ? this.props.fallback : this.props.children;
  }
}

/** Monaco in a fixed-height box (no layout shift), with a text area fallback. */
export function CodeEditor(props: CodeEditorProps) {
  return (
    <div className={s.editorBox} style={{ height: props.height }}>
      <Fallback fallback={<TextEditor {...props} />}>
        <Monaco {...props} />
      </Fallback>
    </div>
  );
}
