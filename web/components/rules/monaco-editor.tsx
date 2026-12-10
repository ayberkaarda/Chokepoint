"use client";

// The Monaco editor, bundled from the local monaco-editor package: the loader
// is pointed at the imported module, so nothing is fetched from a CDN, and
// the workers are built from local entry files (allowed by worker-src 'self').

import Editor, { loader, type OnMount } from "@monaco-editor/react";
import * as monaco from "monaco-editor";
import { useEffect, useRef } from "react";
import type { Problem } from "@/lib/rules/validate";
import type { JsonSchema } from "@/lib/rules/schema";
import type { CodeEditorProps } from "./code-editor";

type Env = { getWorker(id: string, label: string): Worker };

(self as unknown as { MonacoEnvironment: Env }).MonacoEnvironment = {
  getWorker(_id, label) {
    if (label === "json") {
      return new Worker(new URL("./workers/json.worker.ts", import.meta.url), { type: "module" });
    }
    return new Worker(new URL("./workers/editor.worker.ts", import.meta.url), { type: "module" });
  },
};

loader.config({ monaco });

const THEME = "chokepoint";

monaco.editor.defineTheme(THEME, {
  base: "vs-dark",
  inherit: true,
  rules: [
    { token: "", foreground: "e6e3da" },
    { token: "type", foreground: "b3afa5" },
    { token: "type.yaml", foreground: "b3afa5" },
    { token: "string.key.json", foreground: "b3afa5" },
    { token: "string", foreground: "e6e3da" },
    { token: "string.value.json", foreground: "e6e3da" },
    { token: "number", foreground: "ff7ac6" },
    { token: "number.yaml", foreground: "ff7ac6" },
    { token: "keyword", foreground: "ff7ac6" },
    { token: "keyword.json", foreground: "ff7ac6" },
    { token: "comment", foreground: "8e8a81" },
    { token: "operators", foreground: "8e8a81" },
    { token: "delimiter", foreground: "8e8a81" },
    { token: "delimiter.bracket", foreground: "8e8a81" },
  ],
  colors: {
    "editor.background": "#0e0e0f",
    "editor.foreground": "#e6e3da",
    "editorGutter.background": "#0e0e0f",
    "editorLineNumber.foreground": "#8e8a81",
    "editorLineNumber.activeForeground": "#e6e3da",
    "editor.lineHighlightBackground": "#161618",
    "editor.lineHighlightBorder": "#00000000",
    "editor.selectionBackground": "#ff7ac64d",
    "editor.inactiveSelectionBackground": "#ff7ac626",
    "editorCursor.foreground": "#ff7ac6",
    "editorIndentGuide.background1": "#2c2c30",
    "editorIndentGuide.activeBackground1": "#3a3a3f",
    "editorWhitespace.foreground": "#3a3a3f",
    "editorError.foreground": "#ff6b6b",
    "editorWarning.foreground": "#f2c14e",
    "editorWidget.background": "#161618",
    "editorWidget.border": "#3a3a3f",
    "editorHoverWidget.background": "#161618",
    "editorHoverWidget.border": "#3a3a3f",
    "editorSuggestWidget.background": "#161618",
    "editorSuggestWidget.border": "#3a3a3f",
    "editorSuggestWidget.selectedBackground": "#1d1d20",
    "editorBracketMatch.background": "#ff7ac626",
    "editorBracketMatch.border": "#00000000",
    "scrollbarSlider.background": "#3a3a3f80",
    "scrollbarSlider.hoverBackground": "#3a3a3f",
    "editorOverviewRuler.border": "#00000000",
    focusBorder: "#ff7ac6",
    "editorBracketHighlight.foreground1": "#8e8a81",
    "editorBracketHighlight.foreground2": "#8e8a81",
    "editorBracketHighlight.foreground3": "#8e8a81",
    "editorBracketHighlight.foreground4": "#8e8a81",
    "editorBracketHighlight.foreground5": "#8e8a81",
    "editorBracketHighlight.foreground6": "#8e8a81",
  },
});

const SCHEMA_URI = "inmemory://chokepoint/rules.schema.json";

function configureJson(schema: JsonSchema | undefined) {
  // Completion and hovers from the schema in JSON mode; problems come from
  // the page's own validation, so the language's diagnostics stay off.
  monaco.json.jsonDefaults.setDiagnosticsOptions({
    validate: false,
    enableSchemaRequest: false,
    schemas: schema ? [{ uri: SCHEMA_URI, fileMatch: ["*"], schema }] : [],
  });
}

function toMarker(p: Problem): monaco.editor.IMarkerData {
  return {
    severity:
      p.severity === "warning" ? monaco.MarkerSeverity.Warning : monaco.MarkerSeverity.Error,
    message: p.message,
    source: p.source === "server" ? "engine" : p.source,
    startLineNumber: p.range.startLine,
    startColumn: p.range.startColumn,
    endLineNumber: p.range.endLine,
    endColumn: p.range.endColumn,
  };
}

export default function MonacoCodeEditor({
  value,
  onChange,
  language,
  readOnly,
  problems,
  changedLines,
  reveal,
  height,
  ariaLabel,
  schema,
}: CodeEditorProps) {
  const editorRef = useRef<monaco.editor.IStandaloneCodeEditor | null>(null);
  const decorations = useRef<monaco.editor.IEditorDecorationsCollection | null>(null);
  // The library reports its own setValue (used for read-only models) as a
  // change; only text that differs from the value we passed in is an edit.
  const incoming = useRef(value);
  useEffect(() => {
    incoming.current = value;
  }, [value]);

  const onMount: OnMount = (editor) => {
    editorRef.current = editor as unknown as monaco.editor.IStandaloneCodeEditor;
    decorations.current = editorRef.current.createDecorationsCollection();
    // A reveal asked for before the editor existed (?route= on load).
    if (reveal) {
      editorRef.current.revealLineNearTop(reveal.line);
      editorRef.current.setPosition({ lineNumber: reveal.line, column: 1 });
    }
    if (typeof document !== "undefined" && document.fonts) {
      void document.fonts.ready.then(() => monaco.editor.remeasureFonts());
    }
  };

  useEffect(() => configureJson(schema), [schema]);

  useEffect(() => {
    const model = editorRef.current?.getModel();
    if (!model) return;
    monaco.editor.setModelMarkers(model, "rules", problems.map(toMarker));
  });

  useEffect(() => {
    const deco = decorations.current;
    if (!deco) return;
    deco.set(
      changedLines.map((line) => ({
        range: new monaco.Range(line, 1, line, 1),
        options: {
          isWholeLine: true,
          className: "cp-changed-line",
          linesDecorationsClassName: "cp-changed-gutter",
        },
      })),
    );
  }, [changedLines, value]);

  useEffect(() => {
    if (!reveal || !editorRef.current) return;
    editorRef.current.revealLineNearTop(reveal.line, monaco.editor.ScrollType.Smooth);
    editorRef.current.setPosition({ lineNumber: reveal.line, column: 1 });
  }, [reveal]);

  return (
    <Editor
      height={height}
      language={language}
      value={value}
      theme={THEME}
      onMount={onMount}
      onChange={(v) => {
        const next = v ?? "";
        // The editor's own option, not the prop: the library may call an
        // older onChange while it swaps a read-only model's text.
        const ro = editorRef.current?.getOption(monaco.editor.EditorOption.readOnly);
        if (!ro && next !== incoming.current) onChange(next);
      }}
      loading={null}
      options={{
        readOnly,
        ariaLabel,
        fontFamily: "var(--font-dm-mono), ui-monospace, monospace",
        fontSize: 12.5,
        lineHeight: 22,
        tabSize: 2,
        insertSpaces: true,
        minimap: { enabled: false },
        links: false,
        bracketPairColorization: { enabled: false },
        matchBrackets: "near",
        scrollBeyondLastLine: false,
        renderLineHighlight: "line",
        lineNumbersMinChars: 3,
        lineDecorationsWidth: 10,
        glyphMargin: false,
        folding: false,
        overviewRulerLanes: 0,
        hideCursorInOverviewRuler: true,
        guides: { indentation: true },
        stickyScroll: { enabled: false },
        padding: { top: 8, bottom: 8 },
        automaticLayout: true,
        accessibilitySupport: "auto",
        tabFocusMode: false,
        fixedOverflowWidgets: true,
        scrollbar: { verticalScrollbarSize: 10, horizontalScrollbarSize: 10, useShadows: false },
      }}
    />
  );
}
