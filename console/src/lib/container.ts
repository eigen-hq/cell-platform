// A container of an app in words and numbers, for the app page, the
// container panel and any agent answer that shows one.
import type { components } from "./api/schema";
import { imageKey } from "./logos";

export type Pod = components["schemas"]["Pod"];
export type Container = Pod["containers"][number];

/** What the container does now: a tone, an icon and a word or two. One that is not ready and has crashed before counts as failing. */
export function status(c: Container): { tone: "ok" | "warn" | "neutral"; icon: "check" | "alert" | "clock"; word: string } {
  if (c.ready) return { tone: "ok", icon: "check", word: "Ready" };
  const word = c.reason || (c.state === "terminated" ? "Stopped" : c.state === "waiting" ? "Waiting" : "Starting");
  return c.state === "terminated" || c.restarts > 0 ? { tone: "warn", icon: "alert", word } : { tone: "neutral", icon: "clock", word };
}

export const mb = (b: number) => (b >= 1 << 30 ? `${(b / (1 << 30)).toFixed(1)} GB` : `${Math.round(b / (1 << 20))} MB`);
export const cores = (v: number) => (v < 0.1 ? v.toFixed(3) : v.toFixed(2)).replace(/\.?0+$/, "") || "0";
export const processor = (v: number) => `${cores(v)} ${cores(v) === "1" ? "core" : "cores"}`;

/** Memory past the limit ends the container (OOMKilled): close to it counts as tight. */
export const tight = (c: Container) => c.memoryUsed !== undefined && c.memoryLimit !== undefined && c.memoryUsed >= 0.9 * c.memoryLimit;

/** The image without its registry: what a person recognizes. */
export const imageOf = (c: Container) => c.image.replace(/^[^/]+\.[^/]+\//, "").replace(/^library\//, "");

/** The names the container's logo may be filed under: its image, then its name. */
export const logoKeysOf = (c: Container) => [imageKey(c.image), c.name];
