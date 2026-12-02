// A log read as it grows: pieces of text in, whole lines out, the newest
// kept. Plain functions, so they can be checked without a browser.

/** How many lines a followed log keeps: older ones fall off the top. */
export const KEEP = 2000;

/** Adds a piece of a log: its complete lines go to the end (at most keep), an unfinished last line waits in rest. */
export function addPiece(lines: string[], rest: string, piece: string, keep = KEEP): { lines: string[]; rest: string } {
  const parts = (rest + piece).split("\n");
  const next = parts.pop() ?? "";
  if (!parts.length) return { lines, rest: next };
  const all = lines.concat(parts.map((l) => l.replace(/\r$/, "")));
  return { lines: all.length > keep ? all.slice(-keep) : all, rest: next };
}

const loud = /\b(warn(ing)?|err(or)?|fatal|panic|crit(ical)?|oomkilled|sigkill)\b/i;
const stampAtStart = /^\[?(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?)\]?\s+/;

/** A line in parts: its time at the start (if it has one, shown as the time of day), the rest, and whether it warns. */
export function lineOf(line: string): { time: string; text: string; warn: boolean } {
  const m = stampAtStart.exec(line);
  const text = m ? line.slice(m[0].length) : line;
  return { time: m ? (m[1] ?? "").slice(11, 19) : "", text, warn: loud.test(text) };
}

/** True as the API reads a flag (Go's strconv.ParseBool). */
export const yes = (v?: string) => ["1", "t", "T", "TRUE", "true", "True"].includes(v ?? "");

/** The query that reads a log again as a step read it, from the step's query values. */
export function logQuery(p: Record<string, string>) {
  return {
    ...(p.pod ? { pod: p.pod } : {}),
    ...(p.container ? { container: p.container } : {}),
    ...(Number(p.tail) > 0 ? { tail: Number(p.tail) } : {}),
    ...(p.since ? { since: p.since } : {}),
    ...(p.contains ? { contains: p.contains } : {}),
    ...(yes(p.previous) ? { previous: true } : {}),
  };
}
