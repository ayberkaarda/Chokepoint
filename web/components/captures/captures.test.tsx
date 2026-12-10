import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { CaptureDetail, ResponseDiff } from "@/lib/api/types";
import { BodyDiff, DiffChips } from "./body-diff";
import { FilterBar } from "./filter-bar";

describe("FilterBar", () => {
  it("highlights terms, blocks malformed filters and applies presets", () => {
    const onSubmit = vi.fn();
    render(<FilterBar value="" onSubmit={onSubmit} matched={3} stored={10} />);
    const input = screen.getByLabelText("Filter");
    fireEvent.change(input, { target: { value: "status:>" } });
    expect(screen.getByRole("alert")).toHaveTextContent("status");
    expect(screen.getByRole("button", { name: "Apply" })).toBeDisabled();

    fireEvent.change(input, { target: { value: "route:/orders -status:2xx" } });
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    fireEvent.submit(input.closest("form")!);
    expect(onSubmit).toHaveBeenCalledWith("route:/orders -status:2xx");

    fireEvent.click(screen.getByRole("button", { name: /errors · status:>=500/ }));
    expect(onSubmit).toHaveBeenLastCalledWith("status:>=500");
    expect(screen.getByText("3 listed of 10 stored")).toBeInTheDocument();
  });

  it("shows the engine's parse error for the applied filter", () => {
    render(
      <FilterBar value="foo" onSubmit={() => {}} serverError={["filter: column 1: bad term"]} />,
    );
    expect(screen.getByRole("alert")).toHaveTextContent("column 1");
  });
});

const base: CaptureDetail = {
  id: "18efd6923383dbe1",
  time: "2026-12-10T08:18:19Z",
  route: "/orders",
  method: "POST",
  host: "h",
  path: "/orders",
  status: 200,
  duration_ms: 1,
  req_size: 0,
  resp_size: 0,
  req_truncated: false,
  resp_truncated: false,
};

describe("BodyDiff", () => {
  it("tints changed lines and leaves a gap for added ones", () => {
    const diff: ResponseDiff = {
      equal: false,
      body: {
        kind: "json",
        equal: false,
        changes: [
          { op: "change", path: "/qty", from: 2, to: 5 },
          { op: "add", path: "/warn", to: "low" },
        ],
      },
      headers: [{ name: "Content-Length", from: ["10"], to: ["20"] }],
    };
    render(
      <>
        <DiffChips diff={diff} />
        <BodyDiff
          diff={diff}
          from={{ title: "Captured", c: { ...base, resp_body: '{"qty":2}' } }}
          to={{ title: "Replay r1", c: { ...base, resp_body: '{"qty":5,"warn":"low"}' } }}
        />
      </>,
    );
    expect(screen.getByText("1 changed")).toBeInTheDocument();
    expect(screen.getByText("1 added")).toBeInTheDocument();
    expect(screen.getByText("1 header differs")).toBeInTheDocument();
    const left = screen.getByLabelText("Captured response body");
    const right = screen.getByLabelText("Replay r1 response body");
    expect(left.textContent).toContain("removed:");
    expect(right.textContent).toContain("added:");
    // Same number of rows on both sides: the added line faces a gap.
    expect(left.querySelectorAll("pre > div")).toHaveLength(
      right.querySelectorAll("pre > div").length,
    );
  });
});
