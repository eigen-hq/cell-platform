// What the ask box suggests: questions from what the cell shows now, by
// rule (guardrail 1). The most pressing come first; a calm cell gets
// questions about its latest work. A question asked lately is left out.
import type { components } from "./api/schema";
import type { Change } from "./change.ts";
import { isUp } from "./home.ts";
import { machineName } from "./text.ts";
import type { IconName } from "./ui/icons.ts";

type App = components["schemas"]["App"];
type Node = components["schemas"]["Node"];
type Backup = components["schemas"]["Backup"];
type Task = components["schemas"]["Task"];

/** A question, and the app it is about: the task then reads inside that app. */
export type Suggestion = { text: string; icon: IconName; app?: string; title?: string };

export type CellNow = {
  apps: App[];
  changes: Change[];
  tasks?: Task[];
  nodes?: Node[];
  backups?: Backup[];
  /** false when no backup target is set; undefined when unknown. */
  target?: boolean;
  /** Confirmed findings of the cell's health check. */
  problems?: number;
  title: (app: string) => string;
  now?: number;
};

const DAY = 86_400_000;

export function suggest(c: CellNow, most = 3): Suggestion[] {
  const now = c.now ?? Date.now();
  // Two apps with one title are told apart by their names.
  const shared = (n: string) => c.apps.filter((a) => c.title(a.name) === c.title(n)).length > 1;
  const title = (n: string) => (shared(n) ? `${c.title(n)} (${n})` : c.title(n));
  const recent = (iso?: string | null, days = 7) => !!iso && now - Date.parse(iso) < days * DAY;
  // A question asked in the last day, or twice, is left out; add says whether it went in.
  const asked = new Set((c.tasks ?? []).filter((t) => recent(t.createdAt, 1)).map((t) => t.input.trim().toLowerCase()));
  const out: Suggestion[] = [];
  const add = (text: string, icon: IconName, app?: string) => {
    const k = text.toLowerCase();
    if (asked.has(k) || out.some((s) => s.text.toLowerCase() === k)) return false;
    // Only an app the cell has: one being installed or removed takes no task.
    out.push(app && c.apps.some((a) => a.name === app) ? { text, icon, app, title: title(app) } : { text, icon });
    return true;
  };
  // At most most of a list, counting only those that went in.
  const some = <T>(list: T[], most: number, one: (x: T) => boolean) => {
    let n = 0;
    for (const x of list) if (n < most && one(x)) n++;
  };

  // Something is wrong.
  // Installs and updates do not answer yet either: only a settled app counts.
  const silent = c.apps.filter((a) => !isUp(a) && (a.phase === "Ready" || a.phase === "NeedsAttention"));
  const askedDown = new Set<string>();
  some(silent, 2, (a) => add(`Why does ${title(a.name)} not answer?`, "pulse", a.name) && !!askedDown.add(a.name));
  for (const n of (c.nodes ?? []).filter((n) => !n.ready)) add(`Why is ${machineName(n.name)} away?`, "server");
  // Each app's last finished change says how its latest work went.
  const endOf = (x: Change) => x.finishedAt ?? x.createdAt;
  const last = new Map<string, Change>();
  for (const x of c.changes.filter((x) => ["Succeeded", "Failed", "RolledBack"].includes(x.phase) && recent(endOf(x))).sort((x, y) => endOf(x).localeCompare(endOf(y)))) last.set(x.app, x);
  const latest = [...last.values()].sort((x, y) => endOf(y).localeCompare(endOf(x)));
  // A failed change of an app suggested above is part of that question.
  some(latest.filter((x) => x.phase !== "Succeeded" && !askedDown.has(x.app)), 1, (x) => add(`Why did the last ${title(x.app)} change fail?`, "changes", x.app));
  if (c.problems) add(c.problems === 1 ? "What is the cell's problem?" : `What are the cell's ${c.problems} problems?`, "pulse");
  const full = (c.nodes ?? [])
    .filter((n) => n.ready && n.disk && n.diskUsed !== undefined)
    .map((n) => ({ n, p: n.diskUsed! / n.disk }))
    .sort((x, y) => y.p - x.p)[0];
  if (full && full.p >= 0.8) add(`What fills ${machineName(full.n.name)}?`, "disk");
  const lastBackup = new Map<string, Backup>();
  // Each app's last finished backup: a retry still running does not hide a failure.
  for (const b of (c.backups ?? []).filter((b) => b.phase === "Completed" || b.phase === "Failed").sort((x, y) => (x.completedAt ?? x.createdAt).localeCompare(y.completedAt ?? y.createdAt))) lastBackup.set(b.app, b);
  some([...lastBackup.values()].filter((b) => b.phase === "Failed"), 1, (b) => add(`Why did the backup of ${title(b.app)} fail?`, "backups", b.app));
  if (c.target === false) add("Where should the backups go?", "backups");

  // Something waits for a person.
  const waiting = c.changes.filter((x) => x.phase === "WaitingForApproval");
  if (waiting.length > 1) add(`Which of the ${waiting.length} waiting changes matters most?`, "changes");
  else if (waiting.length === 1) add(`Is the ${title(waiting[0]!.app)} change safe to approve?`, "changes", waiting[0]!.app);

  // A calm cell: its latest work and its room.
  some(latest.filter((x) => x.phase === "Succeeded"), 1, (x) => add(`Did the last ${title(x.app)} change work?`, "pulse", x.app));
  if (c.changes.filter((x) => recent(endOf(x))).length > 2) add("What changed this week?", "changes");
  if (full && full.p >= 0.6) add(`What fills ${machineName(full.n.name)}?`, "disk");
  if ((c.nodes?.length ?? 0) > 1) add("Which machine has room for a new app?", "server");
  if (c.nodes?.length) add("Which machine works hardest?", "cpu");
  add("What should I look at today?", "cell");

  return out.slice(0, most);
}
