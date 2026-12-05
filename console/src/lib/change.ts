// A change request in plain words: what it does, in which steps, and what
// protects the app while it runs (docs/architecture.md: snapshot, change,
// health check, rollback on failure).
import type { components } from "./api/schema";

export type Change = components["schemas"]["ChangeRequest"];
export type Check = Change["checks"][number];

export const obj = (v: unknown): Record<string, unknown> => (v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : {});

/** The groups a change gives the app, if it sets them. */
export function groupsOf(c: Change): string[] | undefined {
  const p = obj(c.patch);
  const g = obj(p.access).groups;
  return Array.isArray(g) ? [...new Set(g.filter((x): x is string => typeof x === "string"))] : undefined;
}

/** The backup a restore brings back; without one, the API takes the newest. */
export const backupOf = (c: Change) => c.restores || "the newest backup";

/** One sentence for the change; title is the app's name for people. */
export function headline(c: Change, title: string): string {
  const p = obj(c.patch);
  switch (c.action) {
    case "install":
      return `Install ${title}`;
    case "remove":
      return c.deleteData ? `Remove ${title} and delete its data` : `Remove ${title}, keep its data`;
    case "restore":
      return `Bring back ${title} from a backup`;
    case "restart":
      return `Restart ${title}`;
    case "update": {
      const keys = Object.keys(p);
      if (keys.length === 1 && typeof p.version === "string") return `Update ${title} to ${p.version}`;
      if (keys.length === 1 && keys[0] === "access" && Object.keys(obj(p.access)).every((k) => k === "groups")) return `Change who can open ${title}`;
      if (keys.length === 1 && keys[0] === "access" && Object.keys(obj(p.access)).every((k) => k === "ports")) return `Change the ports of ${title}`;
      if (keys.length === 1 && typeof p.secondCopy === "boolean") return p.secondCopy ? `Keep a second copy of the data of ${title}` : `Drop the second copy of the data of ${title}`;
      return `Change the settings of ${title}`;
    }
  }
}

/** The steps the platform runs once the change is approved; checks (E-108) run after the health check. */
export function steps(c: Change): string[] {
  const all = {
    install: ["Check the manifest", "Install", "Health check", "Done"],
    update: ["Backup", "Apply the change", "Health check", "Done"],
    restore: ["Back up the current state", "Bring the backup back", "Health check", "Done"],
    restart: ["Start new pods", "Health check", "Done"],
    remove: ["Backup", "Remove", "Done"],
  }[c.action];
  return c.checks?.length ? [...all.slice(0, -1), "Checks", "Done"] : all;
}

/** How long a check runs past which it is watched after the change (the controller's verifyWindow). */
const VERIFY = 900;
const span = (s: number) => (s % 86400 === 0 ? `${s / 86400} d` : s % 3600 === 0 ? `${s / 3600} h` : s % 60 === 0 ? `${s / 60} min` : `${s} s`);
export const bytes = (b: number) => (b >= 1 << 30 ? `${+(b / (1 << 30)).toFixed(1)} GB` : b >= 1 << 20 ? `${Math.round(b / (1 << 20))} MB` : `${b} bytes`);

/** A figure of a check in plain units: bytes, millicores or restarts. */
export function figure(kind: Check["kind"], v: number): string {
  switch (kind) {
    case "memoryBelow":
      return bytes(v);
    case "cpuBelow":
      return `${+(v / 1000).toFixed(3)} cores`;
    case "responseTimeBelow":
      return v >= 10000 ? "a failed probe" : v >= 1000 ? `${+(v / 1000).toFixed(2)} s` : `${v} ms`;
    case "noRestarts":
      return v === 1 ? "1 restart" : `${v} restarts`;
    case "logLineGone":
      return v === 1 ? "1 line" : `${v} lines`;
  }
}

/** A check in one line. */
export function checkLine(k: Check): string {
  switch (k.kind) {
    case "memoryBelow":
      return `Memory below ${figure(k.kind, k.max ?? 0)} for ${span(k.for)}`;
    case "cpuBelow":
      return `Processor below ${figure(k.kind, k.max ?? 0)} for ${span(k.for)}`;
    case "responseTimeBelow":
      return `Response time below ${figure(k.kind, k.max ?? 0)} for ${span(k.for)}`;
    case "noRestarts":
      return `No restarts for ${span(k.for)}`;
    case "logLineGone":
      return `No log line with "${k.text ?? ""}" for ${span(k.for)}`;
  }
}

/** What a check measured, next to as long a span before the change. */
export function reading(k: Check): string {
  if (k.observed == null) return "";
  const was = k.before == null ? "" : `, ${figure(k.kind, k.before)} before`;
  return `${k.kind === "noRestarts" || k.kind === "logLineGone" ? "" : "Peak "}${figure(k.kind, k.observed)}${was}`;
}

/** Where a check stands. Without a verdict it runs, or never got to. */
export function checkState(c: Change, k: Check): { label: string; tone: "ok" | "wait" | "bad" | "none" } {
  switch (k.state) {
    case "Passed":
      return { label: "Passed", tone: "ok" };
    case "Failed":
      return { label: "Failed", tone: "bad" };
    case "Inconclusive":
      return { label: "Inconclusive", tone: "wait" };
    case "Ended":
      return { label: "Ended", tone: "none" };
  }
  // Checks start once the change is healthy; a change that changed nothing has none.
  if (c.phase === "Succeeded") return c.checkedFrom ? { label: "Watching", tone: "wait" } : { label: "Did not run", tone: "none" };
  if (c.phase === "Running" && c.checkedFrom && !rollingBack(c)) return { label: "Checking", tone: "wait" };
  return { label: open(c) && !rollingBack(c) ? "To come" : "Did not run", tone: "none" };
}

/** The checks with a verdict, counted: "2 passed, 1 inconclusive". */
export function tally(ks: Check[]): string {
  const n = (s: Check["state"]) => ks.filter((k) => k.state === s).length;
  return (["Passed", "Failed", "Inconclusive", "Ended"] as const)
    .filter((s) => n(s))
    .map((s) => `${n(s)} ${s.toLowerCase()}`)
    .join(", ");
}

/** Whether a check goes on after the change succeeded. */
export const watched = (k: Check) => k.for > VERIFY;

/** What a failed check does to the change (E-108). */
export function onFail(c: Change): string {
  const fails: Partial<Record<Change["action"], string>> = {
    update: "rolls the change back",
    install: "fails the install; the app stays for a diagnosis",
    restart: "fails the restart and opens a diagnose task",
  };
  const now = fails[c.action];
  if (!c.checks?.length || !now) return "";
  return `A check that fails within ${VERIFY / 60} minutes ${now}${c.checks.some(watched) ? "; later, a failure opens a diagnose task" : ""}`;
}

/** What a rollback brings back and loses, in one sentence (E-314); "" when nothing goes back by itself. */
export function rollbackLine(c: Change): string {
  const r = c.rollback;
  if (!r || r.kind === "none") return "";
  if (r.kind === "spec") return "A rollback puts the previous settings back on the data as it is: nothing written is lost";
  const names = (r.loses ?? []).map((s) =>
    s === "database" ? "its database" : s === "bucket" ? "its file bucket" : s === "chart" ? "the chart's volumes" : `the volume ${s.replace(/^volume:/, "")}`,
  );
  const into = names.length > 1 ? `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}` : (names[0] ?? "its data");
  const until = c.checks?.length ? `until the rollback, at the latest ${VERIFY / 60} minutes after it runs healthy` : "until the health check gives up";
  return `A rollback brings back the backup taken right before the change: what the app writes into ${into} from then ${until} is lost`;
}

/** How the task's try of the change on the app's copy went (E-319), "" for none. */
export function triedLine(c: Change): string {
  const t = c.tried;
  if (!t) return "";
  const done = t.checks.filter((k) => k.state);
  const passed = done.filter((k) => k.state === "Passed").length;
  const checks = t.checks.length ? `, ${passed} of ${t.checks.length} checks passed` : "";
  switch (t.phase) {
    case "Succeeded":
      return `Tried on a copy first: it ran healthy${checks}`;
    case "Failed":
    case "RolledBack":
      return `Tried on a copy first: it failed${checks}${t.message ? ` (${t.message})` : ""}`;
    default:
      return `Being tried on a copy: ${t.phase.toLowerCase() || "waiting"}`;
  }
}

/** What keeps the app safe while the change runs. */
export const safety = (c: Change): string =>
  ({
    install: "Counts as running only once its health check passes",
    update: "Backup first, rolls back by itself if the health check fails",
    restore: "The current state is backed up first",
    restart: "Settings and data stay as they are; nothing to roll back",
    remove: c.deleteData ? "Backup first; the backups stay in the bucket" : "Backup first; the data stays in the cell for a reinstall",
  })[c.action];

/** Whether a change still waits for someone's decision or is under way. */
export const open = (c: Change) => c.phase === "WaitingForApproval" || c.phase === "Pending" || c.phase === "" || c.phase === "Running";

/** Whether an update goes back: a check or the health check failed it, and the rollback runs. */
export const rollingBack = (c: Change) => c.phase === "Running" && !!c.restore && c.action !== "restore";

/** How a change ended, or where it stands, as a word and a tone. */
export function ended(c: Change): { label: string; tone: "ok" | "wait" | "bad" | "none" } {
  switch (c.phase) {
    case "WaitingForApproval":
      return { label: "Waiting", tone: "wait" };
    case "":
    case "Pending":
      return { label: "Queued", tone: "wait" };
    case "Running":
      return { label: "Running", tone: "wait" };
    case "Succeeded":
      return { label: "Applied", tone: "ok" };
    case "RolledBack":
      return { label: "Rolled back", tone: "bad" };
    case "Failed":
      return { label: "Failed", tone: "bad" };
    case "Rejected":
      return { label: "Declined", tone: "none" };
  }
}

/** Who asked and who decided, in one line. */
export function people(c: Change): string {
  const asked = c.requester.kind === "Agent" ? `proposed by ${c.requester.name}` : `asked for by ${c.requester.name}`;
  const d = c.approval.decision;
  if (d === "Approved" && c.approval.by === "policy:autonomy") return `${asked}, approved automatically (undoable)`;
  // Another option of the same answer was approved (E-247).
  if (d === "Rejected" && c.approval.by === "policy:exclusive") return `${asked}, set aside: another option was chosen`;
  return d && c.approval.by ? `${asked}, ${d === "Approved" ? "approved" : "declined"} by ${c.approval.by}` : asked;
}

/** The steps with their state once the change ran (or did not). */
export function trail(c: Change): { step: string; state: "done" | "failed" | "open" | "skipped" }[] {
  const all = steps(c);
  const last = all.length - 1;
  // The controller writes backup "none" when there was nothing to back up.
  const ran = (step: string, i: number) => ({ step, state: i === 0 && c.backup === "none" && c.action !== "install" && c.action !== "restart" ? ("skipped" as const) : ("done" as const) });
  // A failed check means the health check passed; the checks failed the change.
  const at = all.indexOf("Checks");
  const checked = at >= 0 && c.checks.some((k) => k.state === "Failed");
  const upTo = (i: number) => [...all.slice(0, i).map(ran), { step: all[i]!, state: "failed" as const }];
  switch (c.phase) {
    case "Succeeded":
      return all.map((step, i) => (i === at && !c.checkedFrom ? { step, state: "skipped" as const } : ran(step, i)));
    case "RolledBack":
      // The change ran and failed its health check or a check; the platform went back.
      return [...upTo(checked ? at : all.indexOf("Health check")), { step: "Rolled back", state: "done" }];
    case "Failed":
      if (checked) return upTo(at);
      return [...all.slice(0, last).map((step) => ({ step, state: "open" as const })), { step: "Failed", state: "failed" }];
    default:
      if (rollingBack(c)) return [...upTo(checked ? at : all.indexOf("Health check")), { step: "Rolling back", state: "open" }];
      // Checks under way: everything before them ran.
      return all.map((step, i) => (c.phase === "Running" && c.checkedFrom && i < at ? ran(step, i) : { step, state: "open" }));
  }
}

/** The list with a change the API just accepted, so it counts before the next reload brings it. */
// Who decides what waits, as the API tells the caller: the caller, an
// admin, or some of each (a manager decides only for their departments).
export function deciders(waiting: Change[]): string {
  const mine = waiting.filter((c) => c.mayDecide).length;
  return mine === waiting.length ? "you" : mine ? "you or an admin" : "an admin";
}

export const withChange = (changes: Change[], c: Change): Change[] => [c, ...changes.filter((x) => x.name !== c.name)];

/**
 * What an app gets with this change, read from the manifest it writes: who
 * signs in and opens it, ports, data it keeps, keys, models, the internet.
 * An install says it all; an update only what it touches. warn marks what
 * reaches past the cell's sign-in.
 */
export function grants(c: Change): { icon: "lock" | "users" | "globe" | "disk" | "key" | "spark"; text: string; warn?: boolean }[] {
  const m = obj(c.replace ?? c.patch);
  const install = c.action === "install";
  if (!install && c.action !== "update") return [];
  const access = obj(m.access);
  const needs = obj(m.needs);
  const out: ReturnType<typeof grants> = [];
  const mode = obj(access.auth).mode;
  if (mode === "oidc") out.push({ icon: "lock", text: "People sign in with their cell account" });
  if (mode === "proxy") out.push({ icon: "lock", text: "The cell's sign-in stands in front of it" });
  if (mode === "none") out.push({ icon: "lock", text: "No sign-in: anyone who reaches the address opens it", warn: true });
  const whole = install || !!c.replace;
  const noGroups = !(Array.isArray(access.groups) && access.groups.length);
  if (whole ? noGroups : "groups" in access && noGroups) out.push({ icon: "users", text: "Open to everyone in the cell", warn: !install });
  const ports = Array.isArray(access.ports) ? access.ports.map(obj) : [];
  if (ports.length) out.push({ icon: "globe", text: `Opens ${ports.map((p) => `${p.name} ${p.port}/${p.protocol || "TCP"}`).join(", ")} on the cell's address, past the sign-in`, warn: true });
  const hosts = Array.isArray(access.hosts) ? access.hosts.map(obj) : [];
  if (hosts.length) out.push({ icon: "globe", text: `Serves ${hosts.map((h) => `${h.subdomain} (${h.kind === "tcp" ? "TLS stream" : "web"})`).join(", ")} besides its own address, past the sign-in`, warn: true });
  const db = obj(needs.database);
  const engines: Record<string, string> = { postgres: "PostgreSQL", mariadb: "MariaDB", mysql: "MySQL" };
  if (db.engine) out.push({ icon: "disk", text: `Keeps a ${engines[String(db.engine)] ?? db.engine} database${db.size ? ` of ${db.size}` : ""}${db.memory ? ` with ${db.memory} of memory` : ""}` });
  const vols = Array.isArray(needs.volumes) ? needs.volumes.map(obj) : [];
  if (vols.length) out.push({ icon: "disk", text: `Keeps files on ${vols.map((v) => `${v.name} (${v.size})`).join(", ")}` });
  const creds = Array.isArray(needs.credentials) ? needs.credentials.map(obj) : [];
  if (creds.length) out.push({ icon: "key", text: `Gets keys a person enters: ${creds.map((k) => k.name).join(", ")}` });
  if (typeof needs.models === "string") out.push({ icon: "spark", text: needs.models === "default" ? "Uses the cell's AI model with a key of its own" : `Uses the AI model ${needs.models} with a key of its own` });
  const secrets = Array.isArray(needs.secrets) ? needs.secrets : [];
  if (secrets.length) out.push({ icon: "key", text: `Gets generated passwords of its own: ${secrets.join(", ")}` });
  if (needs.cache) out.push({ icon: "disk", text: "Keeps a cache of its own" });
  if (needs.bucket) out.push({ icon: "disk", text: "Keeps files in a bucket of its own (S3), backed up with the app" });
  if (needs.bucketPublic) out.push({ icon: "globe", text: "Opens its bucket to browsers at the cell's s3 address, through signed links only" });
  if (m.mcp) out.push({ icon: "spark", text: "Offers its tools to the agents of people who may use it" });
  if (whole) out.push(m.owner ? { icon: "globe", text: "Reaches the internet on ports 80 and 443 only" } : { icon: "globe", text: "Reaches the internet and the rest of the cell's network" });
  return out;
}
