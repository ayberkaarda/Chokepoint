"use client";

import { useId, useState, type FormEvent } from "react";
import { Button } from "@/components/ui/ui";
import { AdminError, send } from "@/lib/api/client";
import type { RunReport, Scenario } from "@/lib/api/types";
import s from "./load.module.css";

interface FormValues {
  name: string;
  path: string;
  method: string;
  from: number;
  to: number;
  steps: number;
  duration: number;
  slo: number;
  timeout: number;
}

export const PRESETS: { label: string; values: FormValues }[] = [
  {
    label: "Degrading ramp, 40 s",
    values: {
      name: "degrading ramp 50->800 rps",
      path: "/reports",
      method: "GET",
      from: 50,
      to: 800,
      steps: 0,
      duration: 40,
      slo: 250,
      timeout: 5,
    },
  },
  {
    label: "Short ramp, 20 s",
    values: {
      name: "degrading ramp 50->600 rps, short",
      path: "/reports",
      method: "GET",
      from: 50,
      to: 600,
      steps: 0,
      duration: 20,
      slo: 250,
      timeout: 5,
    },
  },
  {
    label: "Steps 100 → 500",
    values: {
      name: "degrading steps 100->500 rps",
      path: "/reports",
      method: "GET",
      from: 100,
      to: 500,
      steps: 5,
      duration: 40,
      slo: 250,
      timeout: 5,
    },
  },
];

export function toScenario(v: FormValues): Scenario {
  return {
    name: v.name.trim() || undefined,
    path: v.path.trim(),
    method: v.method,
    timeout: `${v.timeout}s`,
    stages: [
      {
        model: "open",
        rate: v.from,
        ...(v.to !== v.from ? { to_rate: v.to } : {}),
        ...(v.steps > 1 && v.to !== v.from ? { steps: v.steps } : {}),
        duration: `${v.duration}s`,
      },
    ],
    slo: { percentile: 99, latency_ms: v.slo },
  };
}

/** Starts a run; shows the API's 409 and 422 answers inline. */
export async function startRun(
  scenario: Scenario,
): Promise<{ ok: true; report: RunReport } | { ok: false; error: string; details: string[] }> {
  try {
    const { data } = await send<RunReport>("POST", "/loadgen/runs", scenario);
    return { ok: true, report: data };
  } catch (e) {
    if (e instanceof AdminError) {
      const error =
        e.status === 409
          ? "A run is already going: stop it or wait for it to end."
          : e.status === 404
            ? "The load generator is off on this proxy."
            : e.status === 422
              ? "The scenario is invalid."
              : e.message;
      return { ok: false, error, details: e.status === 409 ? [] : e.details };
    }
    return { ok: false, error: "The dashboard server did not answer.", details: [] };
  }
}

export function StartForm({
  onStarted,
  onClose,
  maxRps,
}: {
  onStarted: (r: RunReport) => void;
  onClose?: () => void;
  maxRps?: number;
}) {
  const id = useId();
  const [v, setV] = useState<FormValues>(PRESETS[0]!.values);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<{ error: string; details: string[] } | null>(null);

  const num = (k: keyof FormValues) => (e: React.ChangeEvent<HTMLInputElement>) =>
    setV({ ...v, [k]: Number(e.target.value) });
  const str =
    (k: keyof FormValues) => (e: React.ChangeEvent<HTMLInputElement | HTMLSelectElement>) =>
      setV({ ...v, [k]: e.target.value });

  async function submit(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setProblem(null);
    const res = await startRun(toScenario(v));
    setBusy(false);
    if (res.ok) onStarted(res.report);
    else setProblem({ error: res.error, details: res.details });
  }

  const field = (label: string, input: React.ReactNode, wide?: boolean) => (
    <label className={wide ? `${s.field} ${s.fieldWide}` : s.field}>
      {label}
      {input}
    </label>
  );

  return (
    <form className={s.form} onSubmit={submit} aria-labelledby={`${id}-title`}>
      <div className={s.formHead}>
        <h2 className={s.formTitle} id={`${id}-title`}>
          New load run
        </h2>
        <div className={s.presets} role="group" aria-label="Presets">
          {PRESETS.map((p) => (
            <Button
              key={p.label}
              small
              onClick={() => setV(p.values)}
              aria-pressed={v === p.values}
            >
              {p.label}
            </Button>
          ))}
        </div>
      </div>
      <div className={s.fields}>
        {field(
          "Name",
          <input className={s.input} value={v.name} onChange={str("name")} maxLength={120} />,
          true,
        )}
        {field(
          "Path",
          <input
            className={`${s.input} ${s.mono}`}
            value={v.path}
            onChange={str("path")}
            required
          />,
        )}
        {field(
          "Method",
          <select className={s.input} value={v.method} onChange={str("method")}>
            {["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"].map((m) => (
              <option key={m}>{m}</option>
            ))}
          </select>,
        )}
        {field(
          "From, rps",
          <input
            className={s.input}
            type="number"
            min={1}
            max={maxRps}
            value={v.from}
            onChange={num("from")}
            required
          />,
        )}
        {field(
          "To, rps",
          <input
            className={s.input}
            type="number"
            min={1}
            max={maxRps}
            value={v.to}
            onChange={num("to")}
            required
          />,
        )}
        {field(
          "Steps (0 = linear)",
          <input
            className={s.input}
            type="number"
            min={0}
            max={200}
            value={v.steps}
            onChange={num("steps")}
          />,
        )}
        {field(
          "Duration, s",
          <input
            className={s.input}
            type="number"
            min={1}
            max={600}
            value={v.duration}
            onChange={num("duration")}
            required
          />,
        )}
        {field(
          "SLO p99, ms",
          <input
            className={s.input}
            type="number"
            min={1}
            value={v.slo}
            onChange={num("slo")}
            required
          />,
        )}
        {field(
          "Timeout, s",
          <input
            className={s.input}
            type="number"
            min={1}
            max={60}
            value={v.timeout}
            onChange={num("timeout")}
            required
          />,
        )}
      </div>
      {problem && (
        <div className={s.problems} role="alert">
          {problem.error}
          {problem.details.length > 0 && (
            <ul>
              {problem.details.map((d) => (
                <li key={d}>{d}</li>
              ))}
            </ul>
          )}
        </div>
      )}
      <div className={s.formFoot}>
        <Button type="submit" variant="primary" disabled={busy}>
          {busy ? "Starting…" : "Start run"}
        </Button>
        {onClose && (
          <Button variant="quiet" onClick={onClose}>
            Cancel
          </Button>
        )}
      </div>
    </form>
  );
}
