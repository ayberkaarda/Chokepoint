import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { unifiedDiff } from "@/lib/rules/diff";
import type { Validation } from "@/lib/rules/use-validation";
import { localCheck } from "@/lib/rules/validate";
import { buildChecks } from "./apply-panel";
import { TextEditor } from "./code-editor";
import { DiffView } from "./diff-view";
import { sameVersion } from "./rule-editor";

const LIVE = `version: 2
upstreams:
  healthy: { url: http://upstream-healthy:9001 }
routes:
  - match: { path_prefix: /orders }
    upstream: healthy
    breaker: { error_rate: 0.5, min_requests: 20, open_for: 10s }
    faults:
      - { type: delay, ms: 300, probability: 0.1 }
`;

function validation(
  text: string,
  server: Validation["server"],
  extra: Partial<Validation> = {},
): Validation {
  const local = localCheck(text);
  return { ...local, all: local.problems, server, ...extra };
}

describe("buildChecks", () => {
  it("reports a clean draft the proxy accepts", () => {
    const draft = LIVE.replace("open_for: 10s", "open_for: 20s");
    const checks = buildChecks(
      validation(draft, "valid", { serverSummary: { valid: true, routes: 1, upstreams: 1 } }),
      "yaml",
      "bundled",
      localCheck(LIVE).parsed.value as never,
    );
    expect(checks.map((c) => [c.tone, c.text])).toEqual([
      ["ok", "Parses against the rules schema"],
      ["ok", "1 route compiles; the proxy accepts the rule set"],
      ["ok", "Upstream healthy exists"],
      ["ok", "Fault probability 0.1 within 0 to 1"],
      ["waiting", "/orders open_for 20s doubles the time to the first probe"],
    ]);
  });

  it("stops at a syntax error", () => {
    const checks = buildChecks(validation("routes: [", "skipped"), "yaml", "bundled", undefined);
    expect(checks[0]!.tone).toBe("failed");
    expect(checks[0]!.text).toMatch(/^Does not parse as YAML/);
    expect(checks).toHaveLength(2);
  });

  it("says when the proxy refuses the rules or cannot be asked", () => {
    const refused = buildChecks(validation(LIVE, "invalid"), "yaml", "engine", undefined);
    expect(refused[0]!.text).toBe("Parses against the rules schema served by the proxy");
    expect(refused[1]).toMatchObject({ tone: "failed" });
    const down = buildChecks(
      validation(LIVE, "unreachable", { serverError: "HTTP 502" }),
      "yaml",
      "bundled",
      undefined,
    );
    expect(down[1]).toEqual({ tone: "waiting", text: "The proxy could not check it (HTTP 502)" });
  });
});

describe("DiffView", () => {
  it("renders hunks with their route and marks added and removed lines", () => {
    const diff = unifiedDiff(LIVE, LIVE.replace("probability: 0.1", "probability: 0.05"));
    render(<DiffView diff={diff} against="live v2" />);
    expect(screen.getByText("@@ /orders, faults @@")).toBeInTheDocument();
    expect(screen.getByText("1 line changed in 1 route")).toBeInTheDocument();
    expect(screen.getByText("removed:")).toBeInTheDocument();
    expect(screen.getByText("added:")).toBeInTheDocument();
  });

  it("says so when nothing changed", () => {
    render(<DiffView diff={unifiedDiff(LIVE, LIVE)} against="live v2" />);
    expect(screen.getByText("The draft matches live v2.")).toBeInTheDocument();
  });
});

describe("TextEditor fallback", () => {
  it("edits the text and flags lines with problems", () => {
    const onChange = vi.fn();
    const problems = localCheck(LIVE.replace("probability: 0.1", "probability: 3")).problems;
    render(
      <TextEditor
        value={LIVE}
        onChange={onChange}
        language="yaml"
        problems={problems}
        changedLines={[9]}
        height={200}
        ariaLabel="Rules draft"
      />,
    );
    const area = screen.getByRole("textbox", { name: "Rules draft" });
    expect(area).toHaveAttribute("aria-invalid", "true");
    fireEvent.change(area, { target: { value: "routes: []" } });
    expect(onChange).toHaveBeenCalledWith("routes: []");
  });
});

describe("sameVersion", () => {
  it("keeps the ignored version field out of the diff", () => {
    expect(sameVersion("version: 11\nroutes: []\n", "version: 15\n")).toBe(
      "version: 15\nroutes: []\n",
    );
    expect(sameVersion('{\n  "version": 3\n}', '{\n  "version": 9\n}')).toBe(
      '{\n  "version": 9\n}',
    );
  });
});
