// Times as people say them: "4 min ago", "yesterday 14:02", "12 Nov".

const clock = (d: Date) => d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });

/** How long ago a moment was, in the words a person would use. */
export function ago(iso: string | null | undefined, now = Date.now()): string {
  if (!iso) return "never";
  const d = new Date(iso);
  const s = Math.round((now - d.getTime()) / 1000);
  if (s < 45) return "just now";
  if (s < 3600) return `${Math.round(s / 60)} min ago`;
  if (s < 6 * 3600) return `${Math.round(s / 3600)} h ago`;
  const today = new Date(now).toDateString();
  if (d.toDateString() === today) return `today ${clock(d)}`;
  if (d.toDateString() === dayBefore(now)) return `yesterday ${clock(d)}`;
  return d.toLocaleDateString([], { day: "numeric", month: "short" });
}

// The calendar day before, not 24 hours back: a day is 23 or 25 hours long
// when the clocks change.
function dayBefore(now: number): string {
  const d = new Date(now);
  d.setDate(d.getDate() - 1);
  return d.toDateString();
}

/** The day a moment falls on, as a heading: "Today", "Yesterday", "Fri, 27 Nov", with the year when it is another year. */
export function day(iso: string, now = Date.now()): string {
  const d = new Date(iso);
  if (d.toDateString() === new Date(now).toDateString()) return "Today";
  if (d.toDateString() === dayBefore(now)) return "Yesterday";
  const year = d.getFullYear() === new Date(now).getFullYear() ? {} : { year: "numeric" as const };
  return d.toLocaleDateString([], { weekday: "short", day: "numeric", month: "short", ...year });
}

/** The items of each calendar day together (key: the local date), every day once, days and items in the order given. */
export function byDay<T>(items: T[], at: (x: T) => string, now = Date.now()): { key: string; day: string; items: T[] }[] {
  const days = new Map<string, { key: string; day: string; items: T[] }>();
  for (const x of items) {
    const key = new Date(at(x)).toDateString();
    let g = days.get(key);
    if (!g) days.set(key, (g = { key, day: day(at(x), now), items: [] }));
    g.items.push(x);
  }
  return Array.from(days.values());
}

/** The last n days up to today, oldest first, each with the items of that day (key: the local date, as in byDay). */
export function lastDays<T>(items: T[], at: (x: T) => string, n: number, now = Date.now()): { key: string; day: string; items: T[] }[] {
  const days = new Map<string, T[]>();
  for (const x of items) {
    const key = new Date(at(x)).toDateString();
    days.set(key, [...(days.get(key) ?? []), x]);
  }
  return Array.from({ length: n }, (_, i) => {
    const d = new Date(now);
    d.setDate(d.getDate() - (n - 1 - i));
    return { key: d.toDateString(), day: day(d.toISOString(), now), items: days.get(d.toDateString()) ?? [] };
  });
}

/** The time of day, with seconds, for log-like lists. */
export const stamp = (iso: string) => new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });

/** The time of day on a 24-hour clock, for rows under a day heading. */
export const clock24 = (iso: string) => new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
