// A container of an app in words and numbers, for the app page, the
// container panel and any agent answer that shows one.
import type { components } from "./api/schema";

export type Pod = components["schemas"]["Pod"];
export type Container = Pod["containers"][number];

/** ok, bad or wait: a container that is not ready and has crashed before counts as failing. */
export const dot = (c: Container) => (c.ready ? "ok" : c.state === "terminated" || c.restarts > 0 ? "bad" : "wait");

/** What the container does now, in one or two words. */
export const word = (c: Container) =>
  c.ready ? "ready" : c.reason ? c.reason : c.state === "terminated" ? "stopped" : c.state === "waiting" ? "waiting" : "starting";

export const mb = (b: number) => (b >= 1 << 30 ? `${(b / (1 << 30)).toFixed(1)} GB` : `${Math.round(b / (1 << 20))} MB`);
export const cores = (v: number) => (v < 0.1 ? v.toFixed(3) : v.toFixed(2)).replace(/\.?0+$/, "") || "0";
export const processor = (v: number) => `${cores(v)} ${cores(v) === "1" ? "core" : "cores"}`;

/** Memory past the limit ends the container (OOMKilled): close to it counts as tight. */
export const tight = (c: Container) => c.memoryUsed !== undefined && c.memoryLimit !== undefined && c.memoryUsed >= 0.9 * c.memoryLimit;

/** The image without its registry: what a person recognizes. */
export const imageOf = (c: Container) => c.image.replace(/^[^/]+\.[^/]+\//, "").replace(/^library\//, "");
