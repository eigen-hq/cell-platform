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
};

/** What a finding is about, in words. */
export function what(f: Finding): string {
  const [kind, name = ""] = f.id.split("/", 2);
  if (kind === "machine") return `Machine ${machineName(name)}`;
  if (kind === "runtime") return `Containers on ${machineName(name)}`;
  if (kind === "disk") return `Disk of ${machineName(name)}`;
  if (kind === "workloads") return `Services in ${name}`;
  return names[f.id] ?? f.id;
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
