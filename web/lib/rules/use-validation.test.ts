import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useValidation } from "./use-validation";

const TEXT = `routes:
  - match: { path_prefix: /orders }
    upstream: nope
`;

function answer(status: number, body: unknown) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

describe("useValidation", () => {
  const fetchMock = vi.fn();
  beforeEach(() => {
    vi.useFakeTimers();
    vi.stubGlobal("fetch", fetchMock);
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    fetchMock.mockReset();
  });

  it("asks the engine after a pause and maps its problems inline", async () => {
    fetchMock.mockResolvedValue(
      answer(422, {
        error: "invalid rules",
        details: ['routes[0]: upstream "nope" is not defined in upstreams'],
      }),
    );
    const { result } = renderHook(() => useValidation(TEXT, undefined, 300));
    expect(result.current.server).toBe("pending");
    expect(result.current.problems).toEqual([]);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(350);
    });
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe("/api/admin/rules/validate");
    expect(init.method).toBe("POST");
    expect(init.headers["Content-Type"]).toBe("application/json");
    expect(JSON.parse(init.body)).toEqual({
      routes: [{ match: { path_prefix: "/orders" }, upstream: "nope" }],
    });
    expect(result.current.server).toBe("invalid");
    expect(result.current.all).toHaveLength(1);
    expect(result.current.all[0]!.range.startLine).toBe(3);
  });

  it("does not ask the engine while the text does not parse", async () => {
    const { result } = renderHook(() => useValidation("routes: [", undefined, 300));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(400);
    });
    expect(fetchMock).not.toHaveBeenCalled();
    expect(result.current.server).toBe("skipped");
    expect(result.current.all[0]!.source).toBe("parse");
  });

  it("reports a valid document and ignores answers for older text", async () => {
    fetchMock.mockResolvedValue(answer(200, { valid: true, routes: 1, upstreams: 0 }));
    const { result, rerender } = renderHook(({ t }) => useValidation(t, undefined, 300), {
      initialProps: { t: TEXT },
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(350);
    });
    expect(result.current.server).toBe("valid");
    expect(result.current.serverSummary).toEqual({ valid: true, routes: 1, upstreams: 0 });
    rerender({ t: TEXT + "\n" });
    expect(result.current.server).toBe("pending");
  });

  it("says when the engine cannot be reached", async () => {
    fetchMock.mockResolvedValue(answer(502, { error: "admin API unreachable" }));
    const { result } = renderHook(() => useValidation(TEXT, undefined, 100));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(150);
    });
    expect(result.current.server).toBe("unreachable");
    expect(result.current.serverError).toBe("admin API unreachable");
  });
});
