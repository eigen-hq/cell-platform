// Live dictation (E-166): what is said is cut into pieces at pauses, and the
// speech model writes each piece down again while it grows, so the words
// show up while the person speaks. The dictated text stands in the box
// beside what the person types.

/** The rate the speech model hears at. */
export const RATE = 16_000;
/** A pause this long ends a piece. Pieces come back as sentences, so a short pause would end them mid-sentence. */
const PAUSE = RATE;
/** The longest piece: its writing down stays near a second, and the model's memory flat. */
const MAX = 15 * RATE;
/** Kept before the first word, so it is not clipped. */
const LEAD = 0.4 * RATE;

/** Averages the samples down to RATE: a box filter, enough for speech. */
export function down(s: Float32Array, from: number): Float32Array {
  const k = from / RATE;
  if (k <= 1) return s;
  const out = new Float32Array(Math.floor(s.length / k));
  for (let i = 0; i < out.length; i++) {
    const [a, b] = [Math.floor(i * k), Math.floor((i + 1) * k)];
    out[i] = s.subarray(a, b).reduce((x, y) => x + y, 0) / (b - a);
  }
  return out;
}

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

/** A stretch of speech. heard is how much of it text stands for; final once that is all of it after it closed. */
export type Piece = { parts: Float32Array[]; length: number; voiced: boolean; closed: boolean; heard: number; text: string; final: boolean };
const piece = (): Piece => ({ parts: [], length: 0, voiced: false, closed: false, heard: 0, text: "", final: false });
const size = (parts: Float32Array[]) => parts.reduce((n, p) => n + p.length, 0);

/** Cuts the microphone's samples into pieces; the last piece is open. */
export class Cutter {
  pieces: Piece[] = [piece()];
  private levels: number[] = []; // per part of the open piece
  private floor = 0.002; // the room's noise, followed slowly upwards
  private quiet = 0; // samples since the last loud part

  get open(): Piece {
    return this.pieces[this.pieces.length - 1]!;
  }

  push(s: Float32Array) {
    const p = this.open;
    const level = Math.sqrt(s.reduce((a, x) => a + x * x, 0) / (s.length || 1));
    const loud = level > Math.max(0.01, 3 * this.floor);
    this.floor = level < this.floor ? level : this.floor + (level - this.floor) * 0.002;
    p.parts.push(s);
    p.length += s.length;
    this.levels.push(level);
    this.quiet = loud ? 0 : this.quiet + s.length;
    if (loud) p.voiced = true;
    if (!p.voiced) {
      while (p.length - p.parts[0]!.length >= LEAD) {
        p.length -= p.parts.shift()!.length;
        this.levels.shift();
      }
    } else if (this.quiet >= PAUSE) this.cut(p.parts.length);
    else if (p.length >= MAX) {
      // At the quietest part of the last three seconds.
      let at = p.parts.length - 1;
      for (let i = at, n = 0; i > 0 && n < 3 * RATE; n += p.parts[i--]!.length) if (this.levels[i]! < this.levels[at]!) at = i;
      this.cut(at);
    }
  }

  /** Closes the open piece if anything was said in it. */
  end() {
    if (this.open.voiced) this.cut(this.open.parts.length);
  }

  /** Drops every piece. */
  reset() {
    this.pieces = [piece()];
    this.levels = [];
    this.quiet = 0;
  }

  private cut(at: number) {
    const p = this.open;
    const next = piece();
    next.parts = p.parts.splice(at);
    next.length = size(next.parts);
    next.voiced = next.length > 0; // the rest of a long piece is speech
    p.length -= next.length;
    p.closed = true;
    this.levels = this.levels.splice(at);
    this.quiet = 0;
    this.pieces.push(next);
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
