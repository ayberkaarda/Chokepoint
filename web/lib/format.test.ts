import { describe, expect, it } from "vitest";
import { msText } from "./format";

describe("ms", () => {
  it("rounds before choosing the unit (W11)", () => {
    expect(msText(999.6)).toBe("1 s");
    expect(msText(999.4)).toBe("999 ms");
    expect(msText(1210)).toBe("1.21 s");
    expect(msText(99.96)).toBe("100 ms");
    expect(msText(0.3)).toBe("0.3 ms");
    expect(msText(undefined)).toBe("–");
  });
});
