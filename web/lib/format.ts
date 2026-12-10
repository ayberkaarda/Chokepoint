// Number and time formatting shared by every screen. Figures are short:
// a value and a unit the spec renders smaller next to it.

export interface Figure {
  value: string;
  unit: string;
}

/** Milliseconds as "41 ms", "352 ms", "1.21 s", "0.3 ms". */
export function ms(v: number | undefined | null): Figure {
  if (v === undefined || v === null || !Number.isFinite(v)) return { value: "–", unit: "" };
  // Values that round up to 1000 ms are shown in seconds ("1 s", not "1000 ms");
  // below that, rounding never crosses a unit.
  if (v >= 999.5 && v < 1000) v = 1000;
  if (v >= 1000) return { value: trim(v / 1000, v >= 10_000 ? 1 : 2), unit: "s" };
  if (v >= 100) return { value: String(Math.round(v)), unit: "ms" };
  if (v >= 10) return { value: trim(v, 0), unit: "ms" };
  if (v >= 1) return { value: trim(v, 1), unit: "ms" };
  if (v > 0) return { value: trim(v, 2), unit: "ms" };
  return { value: "0", unit: "ms" };
}

export function msText(v: number | undefined | null): string {
  const f = ms(v);
  return f.unit ? `${f.value} ${f.unit}` : f.value;
}

/** Requests per second: "1,296", "12", "0.4". */
export function rps(v: number | undefined | null): string {
  if (v === undefined || v === null || !Number.isFinite(v)) return "–";
  if (v === 0) return "0";
  if (v < 1) return trim(v, 1);
  if (v < 10) return trim(v, 1);
  return Math.round(v).toLocaleString("en-US");
}

export function rpsText(v: number | undefined | null): string {
  return `${rps(v)} rps`;
}

/** A ratio in [0, 1] as a percentage: "9.4", "0.1", "100". */
export function pct(ratio: number | undefined | null, digits = 1): string {
  if (ratio === undefined || ratio === null || !Number.isFinite(ratio)) return "–";
  const p = ratio * 100;
  if (p === 0) return "0";
  if (p >= 99.95 && p <= 100) return "100";
  return p.toFixed(p < 0.1 ? 2 : digits);
}

export function count(v: number | undefined | null): string {
  if (v === undefined || v === null || !Number.isFinite(v)) return "–";
  return Math.round(v).toLocaleString("en-US");
}

/** Bytes as "88 B", "1.2 KiB", "18.4 KiB", "3.1 MiB". */
export function bytes(v: number | undefined | null): string {
  if (v === undefined || v === null || !Number.isFinite(v)) return "–";
  if (v < 1024) return `${v} B`;
  if (v < 1024 * 1024) return `${trim(v / 1024, 1)} KiB`;
  return `${trim(v / 1024 / 1024, 1)} MiB`;
}

function trim(v: number, digits: number): string {
  return v
    .toFixed(digits)
    .replace(/\.0+$/, "")
    .replace(/(\.\d*?)0+$/, "$1");
}

/** "14:11:52" in local time. */
export function clock(t: string | number | Date): string {
  const d = new Date(t);
  return [d.getHours(), d.getMinutes(), d.getSeconds()]
    .map((n) => String(n).padStart(2, "0"))
    .join(":");
}

/** "14:11:52.318" in local time. */
export function clockMs(t: string | number | Date): string {
  const d = new Date(t);
  return `${clock(d)}.${String(d.getMilliseconds()).padStart(3, "0")}`;
}

/** "14:12" in local time. */
export function hhmm(t: string | number | Date): string {
  const d = new Date(t);
  return `${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
}

/** Elapsed seconds as "05:00". */
export function mmss(s: number): string {
  const m = Math.floor(s / 60);
  const r = Math.floor(s % 60);
  return `${String(m).padStart(2, "0")}:${String(r).padStart(2, "0")}`;
}

/** "9 min", "2 h", "3 d" since a time. */
export function ago(t: string | number | Date, now = Date.now()): string {
  const s = Math.max(0, (now - new Date(t).getTime()) / 1000);
  if (s < 60) return `${Math.round(s)} s`;
  if (s < 3600) return `${Math.round(s / 60)} min`;
  if (s < 86400) return `${Math.round(s / 3600)} h`;
  return `${Math.round(s / 86400)} d`;
}

/** Status class of an HTTP status code. */
export function statusClass(code: number): "1xx" | "2xx" | "3xx" | "4xx" | "5xx" | "other" {
  if (code >= 100 && code < 600) return `${Math.floor(code / 100)}xx` as "2xx";
  return "other";
}

/** Colour token class for a status code: 429 waiting, 5xx failed, others ink. */
export function statusTone(code: number): "ok" | "waiting" | "failed" | "ink" {
  if (code === 429) return "waiting";
  if (code >= 500 || code === 444) return "failed";
  return "ink";
}
