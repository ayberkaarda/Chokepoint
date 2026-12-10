import { describe, expect, it } from "vitest";
import { NOTE_MAX_BYTES, decodeNote, encodeNote, noteBytes } from "./note";

describe("version notes", () => {
  it("sends printable ASCII as is", () => {
    expect(encodeNote("limit /search")).toBe("limit /search");
  });

  it("encodes Turkish text as an RFC 8187 value that a Headers object accepts", () => {
    const v = encodeNote("kuralı güncelle");
    expect(v).toBe("UTF-8''kural%C4%B1%20g%C3%BCncelle");
    expect(() => new Headers({ "X-Chokepoint-Note": v })).not.toThrow();
    expect(decodeNote(v)).toBe("kuralı güncelle");
  });

  it("encodes Latin-1 and emoji too, never raw bytes", () => {
    for (const s of ["café", "ş ğ ı İ", "rollout 🚀", "it's (a) *note*"]) {
      const v = encodeNote(s);
      expect(v).toMatch(/^[\x21-\x7e ]*$/);
      expect(decodeNote(v)).toBe(s);
    }
  });

  it("escapes ASCII that would read as an encoded value", () => {
    expect(decodeNote(encodeNote("UTF-8''x"))).toBe("UTF-8''x");
  });

  it("counts the limit in bytes of what is sent", () => {
    expect(noteBytes("a".repeat(200))).toBe(200);
    expect(noteBytes("ı".repeat(34))).toBe(7 + 34 * 6);
    expect(noteBytes("ı".repeat(32))).toBeLessThanOrEqual(NOTE_MAX_BYTES);
  });

  it("leaves malformed encoded values readable", () => {
    expect(decodeNote("UTF-8''%FF%FE")).toBe("UTF-8''%FF%FE");
    expect(decodeNote(undefined)).toBeUndefined();
  });
});
