"use client";

import { usePathname, useRouter, useSearchParams } from "next/navigation";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { usePrefersReducedMotion } from "@/components/charts/use-width";
import { Page } from "@/components/shell/page";
import { PauseIcon, PlayIcon } from "@/components/ui/icons";
import { Actions, Button, EmptyState, ErrorState, PageHeader, Skeleton } from "@/components/ui/ui";
import { AdminError, getJson } from "@/lib/api/client";
import type { CaptureDetail, CaptureList, CaptureStore, CaptureSummary } from "@/lib/api/types";
import { addTerm } from "@/lib/captures/filter";
import { facets, mergeCaptures, newIds } from "@/lib/captures/stream";
import { count } from "@/lib/format";
import { CaptureInspector } from "./capture-inspector";
import { CaptureTable } from "./capture-table";
import s from "./captures.module.css";
import { FacetStrip } from "./facet-strip";
import { FilterBar } from "./filter-bar";
import { routeRule, useRules } from "./use-rules";

const POLL_MS = 1500;
const PAGE = 100;
/** Rows kept while streaming; "Load older" widens it. */
const WINDOW = 50;

type ListState =
  | { kind: "loading" }
  | { kind: "disabled" }
  | { kind: "error"; message: string; details?: string[] }
  | { kind: "ok" };

export function CaptureExplorer() {
  const params = useSearchParams();
  const router = useRouter();
  const pathname = usePathname();
  const q = params.get("q") ?? "";
  const selected = params.get("id") ?? undefined;
  const reduced = usePrefersReducedMotion();
  const rules = useRules();

  const [rows, setRows] = useState<CaptureSummary[]>([]);
  const [fresh, setFresh] = useState<Set<string>>(new Set());
  const [state, setState] = useState<ListState>({ kind: "loading" });
  const [stored, setStored] = useState<number>();
  const [store, setStore] = useState<CaptureStore>();
  const [paused, setPaused] = useState(false);
  const [older, setOlder] = useState<{ before?: string; partial: boolean; loading: boolean }>({
    partial: false,
    loading: false,
  });
  const [rate, setRate] = useState(0);
  const [picking, setPicking] = useState(false);
  const [detail, setDetail] = useState<{ id: string; data?: CaptureDetail; error?: string }>();
  const [windowSize, setWindowSize] = useState(WINDOW);
  const windowRef = useRef(windowSize);
  useEffect(() => {
    windowRef.current = windowSize;
  }, [windowSize]);
  const rowsRef = useRef(rows);
  useEffect(() => {
    rowsRef.current = rows;
  }, [rows]);

  const setParams = useCallback(
    (patch: Record<string, string | undefined>) => {
      const next = new URLSearchParams(params.toString());
      for (const [k, v] of Object.entries(patch)) {
        if (v) next.set(k, v);
        else next.delete(k);
      }
      const str = next.toString();
      router.replace(str ? `${pathname}?${str}` : pathname, { scroll: false });
    },
    [params, pathname, router],
  );

  // A new filter starts a new listing.
  const [listedQ, setListedQ] = useState(q);
  if (listedQ !== q) {
    setListedQ(q);
    setRows([]);
    setFresh(new Set());
    setState({ kind: "loading" });
    setOlder({ partial: false, loading: false });
    setWindowSize(WINDOW);
  }

  // Poll the newest page while streaming.
  useEffect(() => {
    let alive = true;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const tick = async () => {
      try {
        const { data } = await getJson<CaptureList>("/captures", { q, limit: PAGE });
        if (!alive) return;
        const prev = rowsRef.current;
        const merged = mergeCaptures(prev, data.captures, windowRef.current);
        const added = newIds(prev, merged);
        // Matching rate at the newest end: the page's own time span.
        const list = data.captures;
        if (list.length >= 2) {
          const span = (Date.parse(list[0]!.time) - Date.parse(list[list.length - 1]!.time)) / 1000;
          setRate(span > 0 ? (list.length - 1) / span : 0);
        } else {
          setRate(0);
        }
        setFresh(prev.length === 0 || reduced ? new Set() : added);
        setRows(merged);
        setStored(data.stored);
        setStore(data.store);
        setState({ kind: "ok" });
        // A partial newest page keeps its continuation until the user follows it.
        setOlder((o) =>
          o.loading || (o.partial && o.before)
            ? o
            : {
                before: data.partial ? data.next_before : merged[merged.length - 1]?.id,
                partial: Boolean(data.partial),
                loading: false,
              },
        );
      } catch (e) {
        if (!alive) return;
        if (e instanceof AdminError && e.status === 404 && /disabled/i.test(e.message)) {
          setState({ kind: "disabled" });
          return;
        }
        if (e instanceof AdminError && e.status === 400) {
          setState({ kind: "error", message: e.message, details: e.details });
          return;
        }
        setState({ kind: "error", message: e instanceof Error ? e.message : String(e) });
      }
      if (alive && !paused) timer = setTimeout(tick, POLL_MS);
    };
    void tick();
    return () => {
      alive = false;
      if (timer) clearTimeout(timer);
    };
  }, [q, paused, reduced]);

  const loadOlder = async () => {
    if (!older.before) return;
    setOlder((o) => ({ ...o, loading: true }));
    try {
      const { data } = await getJson<CaptureList>("/captures", {
        q,
        limit: PAGE,
        before: older.before,
      });
      const grown = Math.min(5000, windowRef.current + data.captures.length);
      windowRef.current = grown;
      setWindowSize(grown);
      setRows((r) => mergeCaptures(r, data.captures, grown));
      setOlder({
        before: data.partial
          ? data.next_before
          : (data.captures[data.captures.length - 1]?.id ?? data.next_before),
        partial: Boolean(data.partial),
        loading: false,
      });
    } catch (e) {
      setOlder((o) => ({ ...o, loading: false }));
      setState({ kind: "error", message: e instanceof Error ? e.message : String(e) });
    }
  };

  // Detail of the selected capture.
  useEffect(() => {
    if (!selected) return;
    let alive = true;
    getJson<CaptureDetail>(`/captures/${selected}`).then(
      (a) => alive && setDetail({ id: selected, data: a.data }),
      (e: unknown) =>
        alive &&
        setDetail({
          id: selected,
          error:
            e instanceof AdminError && e.status === 404
              ? "This capture is no longer in the store (the ring keeps the newest entries)."
              : e instanceof Error
                ? e.message
                : String(e),
        }),
    );
    return () => {
      alive = false;
    };
  }, [selected]);

  const onSelect = (id: string) => {
    if (picking && selected && id !== selected) {
      setPicking(false);
      router.push(`/captures/${selected}?with=${id}`);
      return;
    }
    setParams({ id });
  };

  useEffect(() => {
    if (!picking) return;
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && setPicking(false);
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [picking]);

  const f = useMemo(() => facets(rows), [rows]);
  const upstreamOf = useCallback((route: string) => routeRule(rules, route)?.upstream, [rules]);
  const current = detail && detail.id === selected ? detail : undefined;

  const serverError = state.kind === "error" && state.details?.length ? state.details : undefined;

  return (
    <Page
      inspectorLabel="Selected capture"
      inspector={
        <div
          style={{
            position: "sticky",
            top: 76,
            maxHeight: "calc(100vh - 96px)",
            overflowY: "auto",
            marginRight: -10,
            paddingRight: 10,
          }}
        >
          <CaptureInspector
            detail={current?.data}
            error={current?.error}
            loading={Boolean(selected) && !current}
            rules={rules}
            picking={picking}
            onPick={() => setPicking((p) => !p)}
          />
        </div>
      }
    >
      <PageHeader
        title="Captures"
        context="Request and response pairs from the capture tap. Secrets are redacted before storage."
        side={
          <Actions>
            <Button onClick={() => setPaused((p) => !p)} aria-pressed={paused}>
              {paused ? <PlayIcon /> : <PauseIcon />}
              {paused ? "Resume stream" : "Pause stream"}
            </Button>
          </Actions>
        }
      />
      <FilterBar
        value={q}
        onSubmit={(next) => setParams({ q: next || undefined })}
        matched={state.kind === "ok" ? rows.length : undefined}
        stored={stored}
        serverError={serverError}
      />

      {state.kind === "disabled" ? (
        <EmptyState title="Capture is off">
          The proxy runs without the capture tap. Start it with{" "}
          <code className="mono">CHOKEPOINT_CAPTURE=true</code> (the Compose demo does) to record
          exchanges here.
        </EmptyState>
      ) : state.kind === "error" && !serverError ? (
        <ErrorState title="Could not list captures">{state.message}</ErrorState>
      ) : (
        <>
          <FacetStrip f={f} onAdd={(term) => setParams({ q: addTerm(q, term) })} />
          <p className={s.facetHint}>
            Where the listed requests were stopped or altered. Click a stage to add it to the
            filter.
          </p>

          <div className={s.streamHead}>
            <h2 className={s.streamTitle}>
              <span className={`${s.liveDot} ${paused ? s.pausedDot : ""}`} aria-hidden="true" />
              {paused ? "Paused" : `Streaming, ${count(rate)} new/s`}, newest first
            </h2>
            {store && (
              <span className={`${s.streamMeta} tnum`}>
                Ring {count(store.len)} / {count(store.capacity)}
                {store.persistent ? ", persisted to SQLite" : ", in memory"}
              </span>
            )}
          </div>

          {picking && (
            <div className={s.pickBanner} role="status">
              Pick another row to diff its response with {selected}.
              <Button small onClick={() => setPicking(false)}>
                Cancel
              </Button>
            </div>
          )}

          {state.kind === "loading" ? (
            <div style={{ display: "grid", gap: 6 }} aria-busy="true" aria-label="Loading captures">
              {Array.from({ length: 8 }, (_, i) => (
                <Skeleton key={i} height={30} />
              ))}
            </div>
          ) : rows.length === 0 ? (
            older.partial && older.before ? null : (
              <EmptyState title={q ? "No capture matches this filter" : "No captures yet"}>
                {q
                  ? "Try a wider filter, or wait for new traffic: the list updates as it arrives."
                  : "Send traffic through the proxy and the exchanges appear here as they happen."}
              </EmptyState>
            )
          ) : (
            <CaptureTable
              rows={rows}
              selected={selected}
              fresh={fresh}
              pickMode={picking}
              onSelect={onSelect}
              upstreamOf={upstreamOf}
            />
          )}

          {older.partial && older.before && (
            <div className={s.notice} role="status">
              The filter&apos;s time budget ran out before the page was full.
              <Button small onClick={loadOlder} disabled={older.loading}>
                Continue searching older entries
              </Button>
            </div>
          )}
          {!older.partial && older.before && rows.length > 0 && (
            <div className={s.tableFoot}>
              <Button small onClick={loadOlder} disabled={older.loading}>
                {older.loading ? "Loading…" : "Load older"}
              </Button>
              <span className="tnum">{count(rows.length)} listed</span>
            </div>
          )}
        </>
      )}
    </Page>
  );
}
