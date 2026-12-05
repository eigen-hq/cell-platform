// What the operator found in the layers under the apps (E-212).
import { api } from "./api/client";
import type { components } from "./api/schema";
import { machineName } from "./text";

export type Health = components["schemas"]["CellHealth"];
export type Finding = Health["findings"][number];

const names: Record<string, string> = {
  scheduling: "Pods without a machine",
  "tls-issuer": "Certificate issuer",
  "identity-db": "Login database",
  "platform-db": "Platform database",
  "login-cert": "Login certificate",
  storage: "Storage",
  volumes: "Volumes",
  "backup-target": "Backup target",
  "health-checks": "Health checks",
  metrics: "Metrics store",
  certificates: "Certificates",
};

/** What a finding is about, in words; viewers get no detail, so the name
 * carries the meaning. */
export function what(f: Finding, title: (app: string) => string = (a) => a): string {
  const [kind, name = ""] = f.id.split("/", 2);
  const who = f.layer === "app" ? title(f.component) : `Namespace ${name}`;
  if (kind === "machine") return `Machine ${machineName(name)}`;
  if (kind === "runtime") return `Containers on ${machineName(name)}`;
  if (kind === "disk") return `Disk of ${machineName(name)} fills up`;
  if (kind === "workloads") return `Services in ${name}`;
  if (kind === "oom") return `${who} ran out of memory`;
  if (kind === "restarts") return `${who} restarts again and again`;
  if (kind === "memory") return `${who} near its memory limit`;
  if (kind === "cert") return `Certificate ${f.id.split("/")[2] ?? ""} not renewed`;
  if (kind === "backup") return `${who} has no working backup`;
  if (kind === "backup-target" && f.severity === "warn" && f.detail?.startsWith("the hourly check")) return "Backup target failed its check";
  return names[f.id] ?? f.id;
}

/** The default warnings IT hears of by mail (E-260, E-262). */
const defaults = ["oom", "restarts", "memory", "cert", "disk", "backup", "backup-target"];
export const isDefaultWarning = (f: Finding) => f.severity === "warn" && defaults.includes(f.id.split("/", 1)[0] ?? "");

/** Whether IT was mailed of a warning, in words, or "". */
export function told(f: Finding): string {
  const w = f.warned ?? "";
  if (/^\d{4}-/.test(w)) return "the admins were mailed";
  if (w.startsWith("nobody")) return "no admin has a mail address";
  if (w.startsWith("with the diagnose task")) {
    const mark = w.split(": ").slice(1).join(": ");
    const mail = /^\d{4}-/.test(mark) ? ", the admins were mailed" : mark.startsWith("nobody") ? ", no admin has a mail address" : mark.startsWith("with the cell's incident") ? ", part of the cell's incident" : "";
    return `the ops agent took it up${mail}`;
  }
  return w;
}

/** The findings about one machine. */
export const onMachine = (h: Health | null, name: string) =>
  h?.findings.filter((f) => [`machine/${name}`, `runtime/${name}`, `disk/${name}`].includes(f.id)) ?? [];

/** Since when, if the operator ever checked. */
export const known = (f: Finding) => !f.since.startsWith("0001-");

// healthOf reads the findings, or null when they cannot be read: the views
// show their own data without them.
export const healthOf = (): Promise<Health | null> =>
  api.GET("/v0/health").then(
    (r) => r.data ?? null,
    () => null,
  );
