// Version notes travel in the X-Chokepoint-Note request header. Header values
// must be Latin-1 for fetch and the engine stores the raw bytes, so a note
// that is not printable ASCII is sent as an RFC 8187 extended value:
// UTF-8''<percent-encoded UTF-8>. The dashboard decodes that form when it
// shows a note, so notes read correctly whether or not the engine decodes.

export const NOTE_HEADER = "X-Chokepoint-Note";
/** The engine keeps at most this many bytes of a note's UTF-8 text (after decoding). */
export const NOTE_MAX_BYTES = 200;
/** The longest header value a note can need: the prefix plus %XX per byte. */
export const NOTE_MAX_HEADER = 7 + 3 * NOTE_MAX_BYTES;

const PRINTABLE_ASCII = /^[\x20-\x7e]*$/;
const EXT_VALUE = /^utf-8''/i;

/** RFC 8187 attr-char: ALPHA / DIGIT / "!#$&+-.^_`|~"; everything else is %XX. */
function pctEncode(s: string): string {
  let out = "";
  for (const b of new TextEncoder().encode(s)) {
    const c = String.fromCharCode(b);
    out += /[A-Za-z0-9!#$&+\-.^_`|~]/.test(c)
      ? c
      : `%${b.toString(16).toUpperCase().padStart(2, "0")}`;
  }
  return out;
}

/** The header value for a note (already trimmed). */
export function encodeNote(note: string): string {
  // Printable ASCII that does not itself look like an extended value goes as is.
  if (PRINTABLE_ASCII.test(note) && !EXT_VALUE.test(note)) return note;
  return `UTF-8''${pctEncode(note)}`;
}

/** UTF-8 bytes of a note's text (what the engine's limit counts). */
export function noteBytes(note: string): number {
  return new TextEncoder().encode(note.trim()).length;
}

/** Cuts a note to at most `max` UTF-8 bytes without splitting a character. */
export function truncateNote(note: string, max = NOTE_MAX_BYTES): string {
  let out = "";
  let used = 0;
  for (const ch of note) {
    const n = new TextEncoder().encode(ch).length;
    if (used + n > max) break;
    out += ch;
    used += n;
  }
  return out;
}

/** Decodes an RFC 8187 extended value; any other text is returned as is. */
export function decodeNote(value: string | undefined): string | undefined {
  if (value === undefined || !EXT_VALUE.test(value)) return value;
  try {
    return new TextDecoder("utf-8", { fatal: true }).decode(
      Uint8Array.from(
        value
          .slice(7)
          .match(/%[0-9A-Fa-f]{2}|[\s\S]/g)
          ?.map((t) => (t.length === 3 ? parseInt(t.slice(1), 16) : t.charCodeAt(0))) ?? [],
      ),
    );
  } catch {
    return value;
  }
}
