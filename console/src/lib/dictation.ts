// Live dictation (E-167): the speech model writes the recording down again
// while it grows, so the words show up while the person speaks. The dictated
// text stands in the box beside what the person types.

/** The rate the speech model hears at. */
export const RATE = 16_000;
/** Samples as a WAV file: 16-bit mono PCM. */
export function wav(parts: Float32Array[], rate = RATE): Blob {
  const n = parts.reduce((a, p) => a + p.length, 0);
  const v = new DataView(new ArrayBuffer(44 + 2 * n));
  const tag = (o: number, s: string) => [...s].forEach((c, i) => v.setUint8(o + i, c.charCodeAt(0)));
  tag(0, "RIFF");
  v.setUint32(4, 36 + 2 * n, true);
  tag(8, "WAVE");
  tag(12, "fmt ");
  v.setUint32(16, 16, true);
  v.setUint16(20, 1, true); // PCM
  v.setUint16(22, 1, true); // mono
  v.setUint32(24, rate, true);
  v.setUint32(28, 2 * rate, true);
  v.setUint16(32, 2, true);
  v.setUint16(34, 16, true);
  tag(36, "data");
  v.setUint32(40, 2 * n, true);
  let o = 44;
  for (const p of parts)
    for (const x of p) {
      v.setInt16(o, Math.max(-1, Math.min(1, x)) * 0x7fff, true);
      o += 2;
    }
  return new Blob([v.buffer], { type: "audio/wav" });
}

/** Speech before a pass: on less, the model guesses the language and the words. */
const FIRST = 2 * RATE;
/** The longest window: past it, its sentences count as done without agreeing. */
const MAX = 20 * RATE;
/** A window this long with nothing said in it keeps only its last second. */
const QUIET = 5 * RATE;

/** A sentence of what the model wrote down, its times in seconds from the window's start. */
export type Segment = { start: number; end: number; text: string };

const same = (t: string) => t.toLowerCase().replace(/[^\p{L}\p{N}]+/gu, " ").trim();
const said = (s: Segment[]) =>
  s
    .map((x) => x.text.trim())
    .filter(Boolean)
    .join(" ");

/**
 * Agrees on what was said while the recording grows, by local agreement as
 * ufal/whisper_streaming does it: the window of the recording from `from` on
 * is written down again and again. A sentence written the same in two passes
 * in a row, with more after it, is done; the window then starts after it, so
 * it stays short.
 */
export class Agreement {
  /** Where the window starts, in samples of the recording. */
  from = 0;
  private last: string[] = []; // the sentences of the pass before
  private shown = 0; // where the words of the pass before end, in samples

  /** A recording this long is worth a pass. */
  ready(length: number): boolean {
    return length - this.from >= FIRST;
  }

  /** Takes a pass over the window of a recording this long: what is done now, and what may still change. */
  pass(segments: Segment[], length: number, final = false): { done: string; growing: string } {
    const at = this.from;
    const now = segments.map((x) => same(x.text));
    let k = final ? segments.length : 0;
    if (!final) {
      while (k < segments.length - 1 && now[k] === this.last[k]) k++;
      if (!k && segments.length && length - this.from > MAX) k = Math.max(1, segments.length - 1);
    }
    if (final) this.from = length;
    else if (k) this.from = Math.min(length, this.from + Math.round(segments[k - 1]!.end * RATE));
    else if (!segments.length && length - this.from > QUIET) this.from = length - RATE;
    this.last = final ? [] : now.slice(k);
    this.shown = segments.length ? at + Math.round(segments.at(-1)!.end * RATE) : this.from;
    return { done: said(segments.slice(0, k)), growing: said(segments.slice(k)) };
  }

  /** Forgets the window up to the end of the words shown: the person took them. */
  drop() {
    this.from = Math.max(this.from, this.shown);
    this.last = [];
  }
}

/** Where dictation writes in the box: text still growing fills start to end. */
export type Range = { start: number; end: number };

const spaced = (before: string, text: string) => (text && before && !/\s$/.test(before) ? " " : "") + text;

/** What replaces the range: the text now done, then the text still growing, with spaces to what is around them. */
export function write(value: string, r: Range, done: string, growing: string): { put: string; range: Range } {
  const before = value.slice(0, r.start);
  let a = spaced(before, done);
  let b = spaced(before + a, growing);
  if ((a || b) && /^\S/.test(value.slice(r.end))) {
    if (b) b += " ";
    else a += " ";
  }
  return { put: a + b, range: { start: r.start + a.length, end: r.start + a.length + b.length } };
}

/**
 * Moves the range with the person's edit from old to now; caret is where
 * the edit left the caret. Null when the edit reaches into the range.
 */
export function follow(r: Range, old: string, now: string, caret: number): Range | null {
  const oldEnd = old.length - (now.length - caret); // the edit replaced old[from, oldEnd)
  let from = 0;
  while (from < old.length && from < now.length && old[from] === now[from]) from++;
  from = Math.min(from, caret, oldEnd);
  if (oldEnd <= r.start) {
    const d = now.length - old.length;
    return { start: r.start + d, end: r.end + d };
  }
  return from >= r.end ? r : null;
}
