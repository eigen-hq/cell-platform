// The usage history of a machine or an app (E-87).
import type { components } from "./api/schema";

export type Usage = components["schemas"]["Usage"];

/** The spans the API keeps a history for, with their length in ms. */
export const spans = [
  ["1h", "1 hour", 36e5],
  ["24h", "24 hours", 864e5],
  ["7d", "7 days", 6048e5],
] as const;
export type Span = (typeof spans)[number][0];
export const spanMs = (s: Span) => spans.find((x) => x[0] === s)![2];

/** One figure of the history, the points that have it. */
type Figure = Exclude<keyof Usage["points"][number], "at">;
export const series = (u: Usage, key: Figure) => u.points.flatMap((p) => (p[key] === undefined ? [] : [{ at: p.at, v: p[key] }]));

/** The top of a chart: 15% above the highest point, 1 when all points are 0. */
export const roof = (pts: { v: number }[]): number => 1.15 * pts.reduce((m, p) => Math.max(m, p.v), 0) || 1;

/** A share as a percentage: 99.95% stays 99.95%, not 100%. */
export const percent = (v: number) => `${v >= 1 ? 100 : v >= 0.999 ? (v * 100).toFixed(2) : (v * 100).toFixed(1)}%`;

/** Seconds as ms below one second. */
export const seconds = (v: number) => (v < 1 ? `${Math.round(v * 1000)} ms` : `${v.toFixed(2)} s`);

/** A rate per second as per minute, the scale of a small cell's traffic. */
export const perMinute = (pts: { at: string; v: number }[]) => pts.map((p) => ({ at: p.at, v: p.v * 60 }));
