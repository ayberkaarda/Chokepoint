import { describe, expect, it } from "vitest";
import {
  NOTE_MAX_BYTES,
  NOTE_MAX_HEADER,
  decodeNote,
  encodeNote,
  noteBytes,
  truncateNote,
} from "./note";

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

  it("counts the limit in UTF-8 bytes of the text, before encoding", () => {
    expect(noteBytes("a".repeat(200))).toBe(200);
    expect(noteBytes("ı".repeat(100))).toBe(200);
    expect(noteBytes("ı".repeat(101))).toBe(202);
    // The longest allowed note still fits the header cap once encoded.
    expect(encodeNote("ı".repeat(100)).length).toBeLessThanOrEqual(NOTE_MAX_HEADER);
    expect(encodeNote("🚀".repeat(50)).length).toBeLessThanOrEqual(NOTE_MAX_HEADER);
  });

  it("truncates by bytes without splitting a character", () => {
    expect(truncateNote("ı".repeat(150))).toBe("ı".repeat(100));
    expect(truncateNote("a🚀", 4)).toBe("a");
    expect(noteBytes(truncateNote("pause faults on /şğ".repeat(20)))).toBeLessThanOrEqual(
      NOTE_MAX_BYTES,
    );
  });

  it("leaves malformed encoded values readable", () => {
    expect(decodeNote("UTF-8''%FF%FE")).toBe("UTF-8''%FF%FE");
    expect(decodeNote(undefined)).toBeUndefined();
  });
});
