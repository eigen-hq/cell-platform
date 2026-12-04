// Agent tasks in plain words.
import type { components } from "./api/schema";
import { rollingBack, tally, watched, type Change } from "./change.ts";

export type Task = components["schemas"]["Task"];
export type Finding = NonNullable<components["schemas"]["TaskAnswer"]["findings"]>[number];

/** The longest request the ask box sends (the API's limit). */
export const MAX_ASK = 4000;

const ops = { name: "Ops", does: "diagnoses apps, answers asks, drafts fixes" };
const packer = { name: "Packer", does: "makes an open-source project installable" };

/** The agent that does a kind of task, and what it does. */
export const agents = { diagnose: ops, package: packer, ask: ops } as const satisfies Record<Task["kind"], { name: string; does: string }>;

/** The agent a task names, else the one whose account took it, if any. */
export function agentName(t: Task): string | undefined {
  return t.agent ?? /^cell-agent-([^.]+)\./.exec(t.assignee)?.[1];
}

/** The agent of a task: the one it names or that took it, else the one for its kind. */
export function agentFor(t: Task): { name: string; does: string } {
  const n = agentName(t);
  if (!n) return agents[t.kind];
  const name = n.charAt(0).toUpperCase() + n.slice(1);
  return crew.find((c) => c.name === name) ?? { name, does: "" };
}

/** Each agent once, with the kinds of task it does. */
export const crew: { name: string; does: string; kinds: Task["kind"][] }[] = [
  { ...ops, kinds: ["diagnose", "ask"] },
  { ...packer, kinds: ["package"] },
];

/** One line for a task. */
export function task(t: Task, title: string): string {
  switch (t.kind) {
    case "diagnose":
      return `Find out what is wrong with ${t.app ? title : "the cell"}`;
    case "package":
      return `Package ${title} from a Compose file`;
    case "ask": {
      const q = (t.input ?? "").trim().split("\n")[0] ?? "";
      const short = q.length > 90 ? `${q.slice(0, 89)}…` : q;
      return t.app ? `About ${title}: ${short}` : short || "A question about the cell";
    }
  }
}
/**
 * A task, then its transcript. The agent posts its last items before it
 * finishes the task, so a transcript read after a finished task is whole.
 * A transcript that cannot be read leaves the task readable.
 */
export async function withTranscript<T, I>(
  task: () => Promise<T>,
  items: (t: T) => Promise<I>,
): Promise<{ task: T; items: I | null; err: string }> {
  const t = await task();
  try {
    return { task: t, items: await items(t), err: "" };
  } catch (e) {
    return { task: t, items: null, err: e instanceof Error ? e.message : String(e) };
  }
}

/**
 * Whether the transcript read with task seen still holds for the task as it
 * is now: the agent is not at work on it and nothing moved since, no reply
 * (E-99, also from another admin), no new step, no new answer. A stopped
 * task is always read again: a post of its agent that the API already
 * served may land after the stop, and no field of the task tells when
 * (E-101).
 */
export function transcriptHolds(seen: Task | null, now: Task): boolean {
  return (
    !!seen &&
    now.phase !== "Pending" &&
    now.phase !== "Running" &&
    !now.stopped &&
    seen.name === now.name &&
    seen.phase === now.phase &&
    seen.stepCount === now.stepCount &&
    seen.finishedAt === now.finishedAt &&
    (seen.reply?.at ?? "") === (now.reply?.at ?? "")
  );
}

/** The heading of an answer's findings: the causes, for a diagnosis. */
export const findingsTitle = (kind: Task["kind"]) => (kind === "diagnose" ? "Causes" : "What it found");

/** A finding's status in plain words. */
export const findingState: Record<Finding["status"], string> = { confirmed: "Confirmed", suspected: "Suspected", ruledOut: "Ruled out" };

/** The agent's verdict on a change it proposed, in plain words (E-109). */
export const receiptWord: Record<NonNullable<NonNullable<Task["answer"]>["receipt"]>["outcome"], string> = {
  worked: "Worked",
  didNotWork: "Did not work",
  unclear: "Unclear",
};

/** The key of an option in the list: a later answer that puts another
 * change in its place gets a fresh row, so no half-made decision on the
 * old change carries over to the new one. */
export const optionKey = (o: { change?: string }, i: number) => `${i}:${o.change ?? ""}`;

/** The changes the task proposed that no option of its answer names (E-100), in order. */
export function looseChanges(t: Task): string[] {
  const named = new Set((t.answer?.options ?? []).map((o) => o.change));
  return [...new Set(t.changes ?? [])].filter((n) => !named.has(n));
}

/**
 * A child task that asked back while its parent goes on waits for that
 * agent, not for a person (E-170); once the parent ended, a person answers.
 */
export function asksAgent(t: Task, all: Task[]): boolean {
  if (t.phase !== "WaitingForInput" || !t.parent) return false;
  const p = all.find((x) => x.name === t.parent);
  // A parent that asks in turn holds the question a person answers.
  return p?.phase === "Running" || p?.phase === "Pending" || p?.phase === "WaitingForInput";
}

/** Where a task stands; toAgent: it asked the agent that asked for it. */
export function taskState(t: Task, toAgent = false): { label: string; tone: "ok" | "wait" | "bad" } {
  switch (t.phase) {
    case "Pending":
      return { label: t.reply ? "Reply sent, waiting for the agent" : "Waiting for an agent", tone: "wait" };
    case "Running":
      return { label: `Working, ${t.stepCount} ${t.stepCount === 1 ? "step" : "steps"} so far`, tone: "wait" };
    case "Succeeded":
      return { label: "Done", tone: "ok" };
    case "Failed":
      // A person's stop is no failure of the agent (E-101).
      return t.stopped ? { label: `Stopped by ${t.stopped.by}`, tone: "wait" } : { label: "Could not finish", tone: "bad" };
    case "WaitingForInput":
      return { label: toAgent ? "Waiting for the agent that asked" : "Waiting for your reply", tone: "wait" };
  }
}

export type Stage = { key: "understood" | "causes" | "options" | "approval" | "apply" | "verify" | "watch" | "done"; label: string; state: "done" | "current" | "failed" | "skipped" | "todo"; note: string };

/**
 * Where an answered task stands, stage by stage (E-107): what the agent
 * understood, found and proposed, then the change its answer recommends as
 * the platform runs it, then Done. Only the stages with something in them.
 * A task that has no answer, or works on a reply with its earlier one, has
 * none: the API tells of no stage while an agent works. A change with
 * checks (E-108) adds Verify, the checks of its first 15 minutes, and
 * Watch for the checks that run on after it succeeded; without checks the
 * health check and a rollback are part of Apply.
 */
export function stages(t: Task, changes: Change[]): Stage[] {
  const a = t.answer;
  if (t.phase !== "Succeeded" || !a) return [];
  const out: Stage[] = [];
  if (a.understood) out.push({ key: "understood", label: "Understood", state: "done", note: "" });
  const f = a.findings ?? [];
  if (f.length) {
    const n = (["confirmed", "suspected", "ruledOut"] as const).map((s) => [f.filter((x) => x.status === s).length, findingState[s].toLowerCase()] as const);
    out.push({ key: "causes", label: findingsTitle(t.kind), state: "done", note: n.filter(([k]) => k).map(([k, w]) => `${k} ${w}`).join(", ") });
  }
  const o = a.options ?? [];
  if (o.length) out.push({ key: "options", label: "Options", state: "done", note: o.find((x) => x.recommended)?.title ?? `${o.length} to choose from` });
  // The answer to a change's news (E-109) is about that change, unless it proposes another.
  // Of options that exclude each other (E-247), the one a person approved.
  const approved = o.find((x) => x.change && changes.find((c) => c.name === x.change)?.approval.decision === "Approved");
  const name = (approved ?? o.find((x) => x.recommended && x.change) ?? o.find((x) => x.change))?.change ?? a.receipt?.change;
  if (!name) return [...out, { key: "done", label: "Done", state: "done", note: "" }];
  // A change the list does not hold yet stands nowhere, and is never done.
  const c = changes.find((x) => x.name === name);
  const d = c?.approval.decision;
  const by = c?.approval.by ? ` by ${c.approval.by}` : "";
  const approval: Stage = { key: "approval", label: "Approval", state: "todo", note: "" };
  if (d === "Approved" && c?.approval.by === "policy:autonomy") Object.assign(approval, { state: "done", note: "Automatic, undoable" });
  else if (d === "Approved") Object.assign(approval, { state: "done", note: `Approved${by}` });
  else if (d === "Rejected" || c?.phase === "Rejected") Object.assign(approval, { state: "done", note: `Declined${by}` });
  else if (c && !c.approval.required) Object.assign(approval, { state: "skipped", note: "Not needed" });
  else if (c?.phase === "WaitingForApproval") Object.assign(approval, { state: "current", note: "Waiting for you" });
  const apply: Stage = { key: "apply", label: "Apply", state: "todo", note: "" };
  switch (c?.phase) {
    case "Pending":
      Object.assign(apply, { state: "current", note: "Queued" });
      break;
    case "Running":
      Object.assign(apply, c && rollingBack(c) ? { state: "failed", note: "Rolling back" } : { state: "current", note: "Running" });
      break;
    case "Succeeded":
      Object.assign(apply, { state: "done", note: "Applied" });
      break;
    case "RolledBack":
      Object.assign(apply, { state: "failed", note: "Rolled back" });
      break;
    case "Failed":
      Object.assign(apply, { state: "failed", note: "Failed" });
      break;
    case "Rejected":
      Object.assign(apply, { state: "skipped" });
  }
  const ks = c?.checks ?? [];
  const checks: Stage[] = [];
  let watching = false;
  if (c && ks.length) {
    // Any check that fails before the change succeeded fails the change.
    const failed = c.phase !== "Succeeded" && ks.some((k) => k.state === "Failed");
    const back = rollingBack(c);
    // Checks start once the change is healthy; a change that changed nothing has none.
    const started = !!c.checkedFrom;
    const verify: Stage = { key: "verify", label: "Verify", state: "todo", note: "" };
    if (failed) {
      // The change went in; a check failed it.
      Object.assign(apply, { state: "done", note: "Applied" });
      Object.assign(verify, { state: "failed", note: c.phase === "RolledBack" ? "A check failed, rolled back" : back ? "A check failed, rolling back" : "A check failed" });
    } else if (c.phase === "Running" && started && !back) {
      Object.assign(apply, { state: "done", note: "Applied" });
      Object.assign(verify, { state: "current", note: "Checking" });
    } else if (c.phase === "Succeeded" && started) Object.assign(verify, { state: "done", note: tally(ks.filter((k) => !watched(k))) || "No check failed" });
    else if (c.phase === "Succeeded") Object.assign(verify, { state: "skipped", note: "Did not run" });
    else if (back || c.phase === "RolledBack" || c.phase === "Failed" || c.phase === "Rejected") verify.state = "skipped";
    checks.push(verify);
    const long = ks.filter(watched);
    watching = c.phase === "Succeeded" && started && long.some((k) => !k.state);
    if (long.length) {
      const watch: Stage = { key: "watch", label: "Watch", state: verify.state === "skipped" || verify.state === "failed" ? "skipped" : "todo", note: "" };
      if (c.phase === "Succeeded" && started) {
        // A failure shows at once, also while other checks run on.
        const t = tally(long);
        Object.assign(watch, {
          state: long.some((k) => k.state === "Failed") ? "failed" : watching ? "current" : "done",
          note: watching ? (t ? `${t}, watching the rest` : "Watching") : t,
        });
      }
      checks.push(watch);
    }
  }
  // A change still watched is in, not done.
  const settled = (c?.phase === "Succeeded" && !watching) || c?.phase === "Rejected";
  // The agent's verdict on the change; one that did not work is no done task.
  const rc = a.receipt?.change === name ? a.receipt.outcome : undefined;
  const state = rc === "didNotWork" ? "failed" : settled ? "done" : "todo";
  return [...out, approval, apply, ...checks, { key: "done", label: "Done", state, note: rc ? receiptWord[rc] : "" }];
}

/** How deep the task page looks (E-107), from the answer alone to every message. */
export const depths = [
  ["summary", "Summary"],
  ["reasoning", "Reasoning"],
  ["evidence", "Evidence"],
  ["raw", "Raw"],
] as const;
export type Depth = (typeof depths)[number][0];
const rank = (d: Depth) => depths.findIndex(([k]) => k === d);
/** Whether the page at depth at shows what belongs to depth d. */
export const reaches = (at: Depth, d: Depth) => rank(at) >= rank(d);
/**
 * The depth a task page shows: the kept one, or at least Evidence on the
 * task a jump to a step was made on. Keyed by the task, so the jump ends
 * with its page and no other task inherits it.
 */
export const depthFor = (kept: Depth, jumped: string, task: string): Depth => (jumped && jumped === task && !reaches(kept, "evidence") ? "evidence" : kept);
/** A kept depth, or Summary for anything else. */
export const depthOf = (v: string | null): Depth => depths.find(([k]) => k === v)?.[0] ?? "summary";
