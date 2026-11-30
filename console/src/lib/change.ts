// A change request in plain words: what it does, in which steps, and what
// protects the app while it runs (docs/architecture.md: snapshot, change,
// health check, rollback on failure).
import type { components } from "./api/schema";

export type Change = components["schemas"]["ChangeRequest"];

const obj = (v: unknown): Record<string, unknown> => (v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : {});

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
      return `Change the settings of ${title}`;
    }
  }
}

/** The steps the platform runs once the change is approved. */
export const steps = (c: Change): string[] =>
  ({
    install: ["Check the manifest", "Install", "Health check", "Done"],
    update: ["Backup", "Apply the change", "Health check", "Done"],
    restore: ["Back up the current state", "Bring the backup back", "Health check", "Done"],
    restart: ["Start new pods", "Health check", "Done"],
    remove: ["Backup", "Remove", "Done"],
  })[c.action];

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
  return d && c.approval.by ? `${asked}, ${d === "Approved" ? "approved" : "declined"} by ${c.approval.by}` : asked;
}

/** The steps with their state once the change ran (or did not). */
export function trail(c: Change): { step: string; state: "done" | "failed" | "open" | "skipped" }[] {
  const all = steps(c);
  const last = all.length - 1;
  // The controller writes backup "none" when there was nothing to back up.
  const ran = (step: string, i: number) => ({ step, state: i === 0 && c.backup === "none" && c.action !== "install" && c.action !== "restart" ? ("skipped" as const) : ("done" as const) });
  switch (c.phase) {
    case "Succeeded":
      return all.map(ran);
    case "RolledBack":
      // The change ran and failed its health check; the platform went back.
      return [...all.slice(0, last - 1).map(ran), { step: all[last - 1]!, state: "failed" }, { step: "Rolled back", state: "done" }];
    case "Failed":
      return [...all.slice(0, last).map((step) => ({ step, state: "open" as const })), { step: "Failed", state: "failed" }];
    default:
      return all.map((step) => ({ step, state: "open" }));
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
