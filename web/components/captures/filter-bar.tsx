"use client";

import { useEffect, useRef, useState, useSyncExternalStore, type FormEvent } from "react";
import { Button } from "@/components/ui/ui";
import { filterProblems, tokenize } from "@/lib/captures/filter";
import { count } from "@/lib/format";
import s from "./captures.module.css";

export const PRESETS: { name: string; q: string }[] = [
  { name: "errors", q: "status:>=500" },
  { name: "slow", q: "latency:>250ms" },
  { name: "dropped", q: "status:444" },
  { name: "limited", q: "status:429" },
  { name: "writes", q: "method:POST,PUT,PATCH,DELETE" },
];

const STORE_KEY = "chokepoint.captures.saved";

// Saved filters live in localStorage, read through an external store so
// server and first client render agree.
const listeners = new Set<() => void>();
let cachedRaw: string | null | undefined;
let cachedList: { name: string; q: string }[] = [];

function readSaved(): { name: string; q: string }[] {
  const raw = typeof window === "undefined" ? null : window.localStorage.getItem(STORE_KEY);
  if (raw === cachedRaw) return cachedList;
  cachedRaw = raw;
  try {
    const v = JSON.parse(raw ?? "[]") as unknown;
    cachedList = Array.isArray(v)
      ? v.filter(
          (x): x is { name: string; q: string } =>
            typeof x === "object" && x !== null && typeof (x as { q?: unknown }).q === "string",
        )
      : [];
  } catch {
    cachedList = [];
  }
  return cachedList;
}

function writeSaved(list: { name: string; q: string }[]) {
  window.localStorage.setItem(STORE_KEY, JSON.stringify(list.slice(0, 12)));
  for (const l of listeners) l();
}

const EMPTY: { name: string; q: string }[] = [];

function useSaved() {
  return useSyncExternalStore(
    (fn) => {
      listeners.add(fn);
      return () => listeners.delete(fn);
    },
    readSaved,
    () => EMPTY,
  );
}

export function FilterBar({
  value,
  onSubmit,
  matched,
  stored,
  serverError,
}: {
  value: string;
  onSubmit: (q: string) => void;
  matched?: number;
  stored?: number;
  serverError?: string[];
}) {
  const [draft, setDraft] = useState(value);
  const [synced, setSynced] = useState(value);
  if (synced !== value) {
    // The URL changed (a preset, a facet click, back/forward): follow it.
    setSynced(value);
    setDraft(value);
  }
  const inputRef = useRef<HTMLInputElement>(null);
  const mirrorRef = useRef<HTMLDivElement>(null);
  const saved = useSaved();
  const local = filterProblems(draft);
  const problems = draft === value && serverError?.length ? serverError : local;

  // Keep the highlighted mirror scrolled with the input.
  useEffect(() => {
    const el = inputRef.current;
    const m = mirrorRef.current;
    if (!el || !m) return;
    const sync = () => {
      m.scrollLeft = el.scrollLeft;
    };
    sync();
    el.addEventListener("scroll", sync);
    el.addEventListener("keyup", sync);
    el.addEventListener("click", sync);
    return () => {
      el.removeEventListener("scroll", sync);
      el.removeEventListener("keyup", sync);
      el.removeEventListener("click", sync);
    };
  }, []);

  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (local.length === 0) onSubmit(draft.trim());
  };

  const save = () => {
    const q = draft.trim();
    if (!q || saved.some((x) => x.q === q)) return;
    // Named after its first term's field, e.g. "route" or "status".
    const first = q.replace(/^-/, "").split(" ")[0] ?? "filter";
    const name = first.includes(":") ? first.split(":")[0]! : "text";
    writeSaved([...saved, { name: name.slice(0, 24), q }]);
  };

  const all = [
    ...PRESETS.map((p) => ({ ...p, preset: true })),
    ...saved.map((p) => ({ ...p, preset: false })),
  ];

  return (
    <div className={s.filterBox}>
      <form className={s.filterRow} onSubmit={submit} role="search">
        <label htmlFor="capture-filter" className={s.filterLabel}>
          Filter
        </label>
        <div className={`${s.filterField} ${problems.length ? s.filterInvalid : ""}`}>
          <div ref={mirrorRef} className={s.mirror} aria-hidden="true">
            {tokenize(draft).map((t, i) => (
              <span key={i} className={`${s[`tk_${t.kind}`] ?? ""} ${t.error ? s.tk_error : ""}`}>
                {t.text}
              </span>
            ))}
          </div>
          <input
            id="capture-filter"
            ref={inputRef}
            className={s.filterInput}
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            placeholder="status:>=500 latency:>250ms -route:/healthz"
            spellCheck={false}
            autoComplete="off"
            aria-invalid={problems.length > 0}
            aria-describedby={problems.length ? "capture-filter-problems" : undefined}
          />
        </div>
        <span className={`${s.matchCount} tnum`} aria-live="polite">
          {matched !== undefined && stored !== undefined
            ? `${count(matched)} listed of ${count(stored)} stored`
            : " "}
        </span>
        <Button type="submit" small disabled={local.length > 0}>
          Apply
        </Button>
        <Button small onClick={save} disabled={!draft.trim()}>
          Save filter
        </Button>
      </form>
      {problems.length > 0 && (
        <ul id="capture-filter-problems" className={s.problems} role="alert">
          {problems.map((p) => (
            <li key={p}>{p}</li>
          ))}
        </ul>
      )}
      <div className={s.saved} aria-label="Saved filters" role="group">
        <span className={s.filterLabel}>Saved</span>
        {all.map((p) => (
          <span key={`${p.preset}-${p.q}`} style={{ display: "inline-flex" }}>
            <button
              type="button"
              className={`${s.savedChip} mono`}
              aria-pressed={value === p.q}
              onClick={() => onSubmit(value === p.q ? "" : p.q)}
              title={p.q}
            >
              {p.name} · {p.q}
            </button>
            {!p.preset && (
              <button
                type="button"
                className={s.savedRemove}
                aria-label={`Remove saved filter ${p.name}`}
                onClick={() => writeSaved(saved.filter((x) => x.q !== p.q))}
              >
                ×
              </button>
            )}
          </span>
        ))}
      </div>
    </div>
  );
}
