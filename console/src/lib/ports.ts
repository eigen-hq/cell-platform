// The ports an app opens on the cell's address besides its web address
// (E-214): what the manifest declares, joined with how each one stands.
import type { components } from "./api/schema";
import { obj, open, type Change } from "./change.ts";

type App = components["schemas"]["App"];
export type Proto = "TCP" | "UDP";
export type Port = { name: string; description?: string; port: number; protocol?: Proto; targetPort?: number; service?: string };
export type PortRow = Port & {
  protocol: Proto;
  // Asked: a change that waits or runs opens it.
  state: App["ports"][number]["state"] | "Asked";
  address?: string;
  message?: string;
  // A change that waits or runs closes it.
  closing?: boolean;
};

const isPort = (p: unknown): p is Port => typeof obj(p).name === "string" && typeof obj(p).port === "number";

/** The ports access.ports of a spec or a patch lists; undefined when it lists none. */
export function portsIn(spec: unknown): Port[] | undefined {
  const ports = obj(obj(spec).access).ports;
  return Array.isArray(ports) ? ports.filter(isPort) : undefined;
}

export const proto = (p: Port): Proto => p.protocol ?? "TCP";
const key = (p: Port) => JSON.stringify([p.name, p.port, proto(p), p.targetPort ?? p.port, p.service ?? ""]);
export const same = (a: Port, b: Port) => key(a) === key(b);

/** The port list an open change of the app sets, if one does. */
export function askedPorts(changes: Change[]): Port[] | undefined {
  for (const c of changes) if (open(c) && c.action === "update" && portsIn(c.patch)) return portsIn(c.patch);
}

/** The app's ports, each with its state; asked is the list an open change sets. */
export function portRows(app: App, asked?: Port[]): PortRow[] {
  const now = portsIn(app.spec) ?? [];
  const rows: PortRow[] = now.map((p) => {
    const st = app.ports.find((s) => s.name === p.name);
    return {
      ...p,
      protocol: proto(p),
      state: st?.state ?? "Waiting",
      address: st?.address,
      message: st ? st.message : "the cell opens it next",
      closing: !!asked && !asked.some((a) => same(a, p)),
    };
  });
  for (const p of asked ?? []) if (!now.some((n) => same(n, p))) rows.push({ ...p, protocol: proto(p), state: "Asked" });
  return rows;
}

const named = (list: Port[]) => list.map((p) => `${proto(p)} ${p.port} (${p.name})`).join(", ");

/** What going from before to after opens and closes, in words. */
export function portsChange(before: Port[], after: Port[]): string {
  const opens = after.filter((a) => !before.some((b) => same(a, b)));
  const closes = before.filter((b) => !after.some((a) => same(a, b)));
  return [opens.length ? `opens ${named(opens)}` : "", closes.length ? `closes ${named(closes)}` : ""].filter(Boolean).join("; ");
}
