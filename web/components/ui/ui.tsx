import Link from "next/link";
import type { ButtonHTMLAttributes, ReactNode } from "react";
import type { BreakerState } from "@/lib/api/types";
import { BoltIcon } from "./icons";
import s from "./ui.module.css";

type Variant = "primary" | "secondary" | "quiet";

function btnClass(variant: Variant = "secondary", small?: boolean, extra?: string) {
  return [
    s.btn,
    variant === "primary" && s.primary,
    variant === "quiet" && s.quiet,
    small && s.small,
    extra,
  ]
    .filter(Boolean)
    .join(" ");
}

export function Button({
  variant,
  small,
  className,
  type = "button",
  ...rest
}: ButtonHTMLAttributes<HTMLButtonElement> & { variant?: Variant; small?: boolean }) {
  return <button type={type} className={btnClass(variant, small, className)} {...rest} />;
}

export function ButtonLink({
  href,
  variant,
  small,
  children,
  external,
  download,
}: {
  href: string;
  variant?: Variant;
  small?: boolean;
  children: ReactNode;
  external?: boolean;
  download?: boolean;
}) {
  if (external || download) {
    return (
      <a
        href={href}
        className={btnClass(variant, small)}
        target={external ? "_blank" : undefined}
        rel={external ? "noopener noreferrer" : undefined}
        download={download || undefined}
      >
        {children}
      </a>
    );
  }
  return (
    <Link href={href} className={btnClass(variant, small)}>
      {children}
    </Link>
  );
}

export type Tone = "accent" | "ok" | "waiting" | "failed" | "running" | "neutral";

export function Chip({
  tone = "neutral",
  children,
  bolt,
  dot,
  title,
  className,
}: {
  tone?: Tone;
  children: ReactNode;
  bolt?: boolean;
  dot?: boolean;
  title?: string;
  className?: string;
}) {
  const toneClass = tone === "neutral" ? "" : s[`chip_${tone}`];
  return (
    <span className={[s.chip, toneClass, className].filter(Boolean).join(" ")} title={title}>
      {bolt && <BoltIcon size={12} />}
      {dot && <span className={s.chipDot} aria-hidden="true" />}
      {children}
    </span>
  );
}

const BREAKER_TONE: Record<BreakerState, Tone> = {
  closed: "ok",
  half_open: "waiting",
  open: "failed",
};
const BREAKER_TEXT: Record<BreakerState, string> = {
  closed: "Closed",
  half_open: "Half-open",
  open: "Open",
};

export function BreakerChip({ state, retryIn }: { state?: BreakerState; retryIn?: number }) {
  if (!state) return <Chip>No data</Chip>;
  const text =
    state === "open" && retryIn !== undefined
      ? `Open, probe in ${Math.ceil(retryIn)} s`
      : BREAKER_TEXT[state];
  return (
    <Chip tone={BREAKER_TONE[state]} dot className={s.breaker}>
      {text}
    </Chip>
  );
}

export function breakerTone(state?: BreakerState): Tone {
  return state ? BREAKER_TONE[state] : "neutral";
}

export function Figure({
  label,
  value,
  unit,
  tone,
  note,
  size,
}: {
  label: string;
  value: string;
  unit?: string;
  tone?: Tone;
  note?: ReactNode;
  size?: "lg" | "md";
}) {
  const color = tone && tone !== "neutral" ? `var(--${tone})` : undefined;
  return (
    <div className={s.figure}>
      <span className={s.figureLabel}>{label}</span>
      <span className={s.figureValue} style={{ color, fontSize: size === "lg" ? 30 : undefined }}>
        {value}
        {unit && <span className={s.figureUnit}>{unit}</span>}
      </span>
      {note && <span className={s.figureNote}>{note}</span>}
    </div>
  );
}

export function PageHeader({
  kicker,
  title,
  mono,
  context,
  side,
}: {
  kicker?: ReactNode;
  title: ReactNode;
  mono?: boolean;
  context?: ReactNode;
  side?: ReactNode;
}) {
  return (
    <div className={s.header}>
      <div style={{ minWidth: 0 }}>
        {kicker && <p className={s.kicker}>{kicker}</p>}
        <h1 className={mono ? `${s.title} ${s.titleMono}` : s.title}>{title}</h1>
        {context && <p className={s.context}>{context}</p>}
      </div>
      {side && <div className={s.headerSide}>{side}</div>}
    </div>
  );
}

export function Actions({ children }: { children: ReactNode }) {
  return <div className={s.actions}>{children}</div>;
}

export function InspectorHead({
  kicker,
  title,
  sub,
}: {
  kicker: ReactNode;
  title: ReactNode;
  sub?: ReactNode;
}) {
  return (
    <div>
      <p className={s.inspKicker}>{kicker}</p>
      <h2 className={s.inspTitle}>{title}</h2>
      {sub && <div style={{ marginTop: 4, color: "var(--ink-2)" }}>{sub}</div>}
    </div>
  );
}

export function SectionTitle({
  children,
  id,
  aside,
}: {
  children: ReactNode;
  id?: string;
  aside?: ReactNode;
}) {
  if (!aside) {
    return (
      <h3 className={s.section} id={id}>
        {children}
      </h3>
    );
  }
  return (
    <div
      style={{ display: "flex", justifyContent: "space-between", alignItems: "baseline", gap: 12 }}
    >
      <h3 className={s.section} id={id}>
        {children}
      </h3>
      <span style={{ fontSize: 13, color: "var(--ink-3)" }}>{aside}</span>
    </div>
  );
}

export function Row({
  label,
  children,
  tone,
}: {
  label: ReactNode;
  children: ReactNode;
  tone?: Tone;
}) {
  const color = tone && tone !== "neutral" ? `var(--${tone})` : undefined;
  return (
    <div className={s.row}>
      <span className={s.rowLabel}>{label}</span>
      <span className={s.rowValue} style={{ color }}>
        {children}
      </span>
    </div>
  );
}

export function EmptyState({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className={s.state}>
      <span className={s.stateTitle}>{title}</span>
      {children}
    </div>
  );
}

export function ErrorState({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className={`${s.state} ${s.stateError}`} role="alert">
      <span className={s.stateTitle}>{title}</span>
      {children}
    </div>
  );
}

export function Skeleton({ height, width = "100%" }: { height: number; width?: number | string }) {
  return <div className={s.skeleton} style={{ height, width }} aria-hidden="true" />;
}

export const uiStyles = s;
