import type { UnifiedDiff } from "@/lib/rules/diff";
import s from "./rules.module.css";

const SIGN = { add: "+", remove: "-", equal: " " } as const;

export function DiffView({ diff, against }: { diff: UnifiedDiff; against: string }) {
  const changed = Math.max(diff.added, diff.removed);
  const aside =
    diff.hunks.length === 0
      ? "no changes"
      : `${changed} ${changed === 1 ? "line" : "lines"} changed${
          diff.routes.length
            ? ` in ${diff.routes.length} ${diff.routes.length === 1 ? "route" : "routes"}`
            : ""
        }`;
  return (
    <section aria-labelledby="diff-title">
      <div className={s.sectionHead}>
        <h2 className={s.sectionTitle} id="diff-title">
          Diff against {against}
        </h2>
        <span className={s.sectionAside}>{aside}</span>
      </div>
      <div className={s.diff} tabIndex={0} aria-label={`Unified diff against ${against}`}>
        {diff.hunks.length === 0 && <div className={s.diffEmpty}>The draft matches {against}.</div>}
        {diff.hunks.map((h, i) => (
          <div key={i}>
            <div className={s.diffHunk}>{h.header}</div>
            {h.lines.map((l, j) => (
              <div
                key={j}
                className={`${s.diffLine} ${
                  l.op === "add" ? s.diffAdd : l.op === "remove" ? s.diffRemove : s.diffEqual
                }`}
              >
                <span className={s.diffSign} aria-hidden="true">
                  {SIGN[l.op]}
                </span>
                <span className="sr-only">
                  {l.op === "add" ? "added: " : l.op === "remove" ? "removed: " : ""}
                </span>
                <span>{l.text || " "}</span>
              </div>
            ))}
          </div>
        ))}
      </div>
    </section>
  );
}
