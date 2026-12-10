"use client";

import { useEffect, useMemo, useState } from "react";
import { AdminError, getJson, send } from "@/lib/api/client";
import type { ValidateResponse } from "@/lib/api/types";
import { RULES_SCHEMA, type JsonSchema } from "./schema";
import {
  localCheck,
  mergeProblems,
  serverProblems,
  type LocalResult,
  type Problem,
} from "./validate";

export type ServerState = "pending" | "valid" | "invalid" | "unreachable" | "skipped";

export interface Validation extends LocalResult {
  /** Local and server problems together, in line order. */
  all: Problem[];
  server: ServerState;
  serverSummary?: ValidateResponse;
  serverError?: string;
}

interface ServerResult {
  text: string;
  state: ServerState;
  problems: Problem[];
  summary?: ValidateResponse;
  error?: string;
}

/**
 * Validates the editor text: locally on every change (syntax and schema),
 * and with the engine (POST /rules/validate) once typing pauses. A server
 * answer only counts for the text it was computed for.
 */
export function useValidation(
  text: string,
  schema: JsonSchema | undefined,
  delayMs = 600,
): Validation {
  const local = useMemo(() => localCheck(text, schema), [text, schema]);
  const [server, setServer] = useState<ServerResult | undefined>();
  const canAsk =
    local.problems.every((p) => p.source !== "parse") && local.parsed.value !== undefined;

  useEffect(() => {
    if (!canAsk) return;
    const ctl = new AbortController();
    const timer = setTimeout(async () => {
      try {
        const { data } = await send<ValidateResponse>(
          "POST",
          "/rules/validate",
          local.parsed.value,
        );
        if (!ctl.signal.aborted) setServer({ text, state: "valid", problems: [], summary: data });
      } catch (e) {
        if (ctl.signal.aborted) return;
        if (e instanceof AdminError && (e.status === 422 || e.status === 400)) {
          const details = e.details.length ? e.details : [e.message];
          setServer({ text, state: "invalid", problems: serverProblems(local.parsed, details) });
        } else {
          setServer({
            text,
            state: "unreachable",
            problems: [],
            error: e instanceof Error ? e.message : String(e),
          });
        }
      }
    }, delayMs);
    return () => {
      ctl.abort();
      clearTimeout(timer);
    };
  }, [text, canAsk, local.parsed, delayMs]);

  const current = server && server.text === text ? server : undefined;
  const state: ServerState = !canAsk ? "skipped" : current ? current.state : "pending";
  return {
    ...local,
    all: mergeProblems(local.problems, current?.problems ?? []),
    server: state,
    serverSummary: current?.summary,
    serverError: current?.error,
  };
}

let schemaPromise: Promise<JsonSchema> | undefined;

/** The engine's rule schema when it serves one (GET /rules/schema), else the bundled copy. */
export function loadSchema(): Promise<JsonSchema> {
  schemaPromise ??= getJson<JsonSchema>("/rules/schema").then(
    ({ data }) => (data && typeof data === "object" && "properties" in data ? data : bundled()),
    () => bundled(),
  );
  return schemaPromise;
}

const bundled = () => RULES_SCHEMA as unknown as JsonSchema;

export function useSchema(): { schema: JsonSchema; source: "engine" | "bundled" } {
  const [state, setState] = useState<{ schema: JsonSchema; source: "engine" | "bundled" }>({
    schema: bundled(),
    source: "bundled",
  });
  useEffect(() => {
    let alive = true;
    void loadSchema().then((s) => {
      if (alive && s !== bundled()) setState({ schema: s, source: "engine" });
    });
    return () => {
      alive = false;
    };
  }, []);
  return state;
}
