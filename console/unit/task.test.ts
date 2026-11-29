// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import type { Change } from "../src/lib/change.ts";
import { depthFor, depthOf, findingsTitle, looseChanges, optionKey, reaches, stages, taskState, transcriptHolds, withTranscript, type Task } from "../src/lib/task.ts";

test("the transcript is read only after the task", async () => {
  const order: string[] = [];
  let finishTask!: (v: string) => void;
  const read = withTranscript(
    () => new Promise<string>((r) => (finishTask = r)).then((v) => (order.push("task"), v)),
    async () => (order.push("items"), ["brief"]),
  );
  await Promise.resolve();
  assert.deepEqual(order, []);
  finishTask("Succeeded");
  assert.deepEqual(await read, { task: "Succeeded", items: ["brief"], err: "" });
  assert.deepEqual(order, ["task", "items"]);
});

test("a transcript that cannot be read leaves the task; a task that cannot be read fails", async () => {
  assert.deepEqual(
    await withTranscript(async () => "Running", () => Promise.reject(new Error("no database"))),
    { task: "Running", items: null, err: "no database" },
  );
  await assert.rejects(withTranscript(() => Promise.reject(new Error("gone")), async () => []), /gone/);
});

test("a transcript holds until the task moves: a reply from anyone, a step, an answer", () => {
  const done = {
    name: "ask-1",
    phase: "Succeeded",
    steps: [{ at: "2026-11-27T10:00:00Z", call: "GET /v0/apps/notes" }],
    finishedAt: "2026-11-27T10:01:00Z",
    reply: null,
  } as unknown as Task;
  assert.equal(transcriptHolds(done, { ...done }), true);
  assert.equal(transcriptHolds(null, done), false);
  // Another admin replied: the task is pending, then answered again.
  const replied = { ...done, phase: "Pending", finishedAt: null, reply: { by: "bob", at: "2026-11-27T10:05:00Z", text: "And?" } } as Task;
  assert.equal(transcriptHolds(done, replied), false);
  const again = { ...replied, phase: "Succeeded", finishedAt: "2026-11-27T10:06:00Z" } as Task;
  assert.equal(transcriptHolds(replied, again), false);
  assert.equal(transcriptHolds(again, { ...again }), true);
  // A question answered by another admin and answered again in one poll.
  const asked = { ...done, phase: "WaitingForInput" } as Task;
  assert.equal(transcriptHolds(asked, { ...asked, phase: "Succeeded", reply: replied.reply }), false);
  // A working task is always read again.
  const working = { ...done, phase: "Running", finishedAt: null } as Task;
  assert.equal(transcriptHolds(working, { ...working }), false);
  assert.equal(transcriptHolds(done, { ...done, steps: [...done.steps, done.steps[0]] }), false);
  // A stopped task: its agent's last post may land after the stop (E-101).
  const stopped = { ...done, phase: "Failed", stopped: { by: "alice", at: "2026-11-27T10:07:00Z" } } as Task;
  assert.equal(transcriptHolds(stopped, { ...stopped }), false);
});

test("an option's change shows with the option; the other changes below, once each", () => {
  const t = {
    kind: "diagnose",
    changes: ["a", "b", "a", "c"],
    answer: { summary: "s", options: [{ title: "Go back", change: "b" }, { title: "Wait" }] },
  } as unknown as Task;
  assert.deepEqual(looseChanges(t), ["a", "c"]);
  assert.deepEqual(looseChanges({ ...t, answer: null }), ["a", "b", "c"]);
  assert.equal(findingsTitle("diagnose"), "Causes");
  assert.equal(findingsTitle("ask"), "What it found");
});

test("a stopped task is no failure of the agent", () => {
  const t = { phase: "Failed", steps: [] } as unknown as Parameters<typeof taskState>[0];
  assert.deepEqual(taskState(t), { label: "Could not finish", tone: "bad" });
  assert.deepEqual(taskState({ ...t, stopped: { by: "alice", at: "" } }), { label: "Stopped by alice", tone: "wait" });
});

test("an option whose change a follow-up replaced is a new row", () => {
  assert.notEqual(optionKey({ change: "a" }, 0), optionKey({ change: "b" }, 0));
  assert.notEqual(optionKey({}, 0), optionKey({ change: "a" }, 0));
  assert.equal(optionKey({ change: "a" }, 1), optionKey({ change: "a" }, 1));
  assert.notEqual(optionKey({}, 0), optionKey({}, 1));
});

test("an answered task shows its stages, then its change as the platform runs it", () => {
  const t = {
    kind: "diagnose",
    phase: "Succeeded",
    steps: [],
    answer: {
      summary: "s",
      understood: "u",
      findings: [{ claim: "a", status: "confirmed" }, { claim: "b", status: "ruledOut" }, { claim: "c", status: "confirmed" }],
      options: [{ title: "Wait" }, { title: "Go back to 1.2", change: "cr-1", recommended: true }],
    },
  } as unknown as Task;
  const c = (phase: Change["phase"], approval: Partial<Change["approval"]> = {}) =>
    [{ name: "cr-1", phase, approval: { required: true, at: null, ...approval } }] as unknown as Change[];
  const at = (changes: Change[]) => stages(t, changes).map((s) => `${s.key}:${s.state}${s.note ? `:${s.note}` : ""}`);
  assert.deepEqual(at(c("WaitingForApproval")), [
    "understood:done",
    "causes:done:2 confirmed, 1 ruled out",
    "options:done:Go back to 1.2",
    "approval:current:Waiting for you",
    "apply:todo",
    "done:todo",
  ]);
  assert.deepEqual(at(c("Pending", { decision: "Approved", by: "alice" })).slice(3), ["approval:done:Approved by alice", "apply:current:Queued", "done:todo"]);
  assert.deepEqual(at(c("Succeeded", { decision: "Approved", by: "alice" })).slice(3), ["approval:done:Approved by alice", "apply:done:Applied", "done:done"]);
  // The health check failed and the platform went back: not done.
  assert.deepEqual(at(c("RolledBack", { decision: "Approved" })).slice(3), ["approval:done:Approved", "apply:failed:Rolled back", "done:todo"]);
  assert.deepEqual(at(c("Rejected", { decision: "Rejected", by: "bob" })).slice(3), ["approval:done:Declined by bob", "apply:skipped", "done:done"]);
  assert.deepEqual(at(c("Running", { required: false })).slice(3), ["approval:skipped:Not needed", "apply:current:Running", "done:todo"]);
  // A change the list does not hold yet is never done.
  assert.deepEqual(at([]).slice(3), ["approval:todo", "apply:todo", "done:todo"]);
});

test("a question without a change ends with its answer; a task at work has no stages", () => {
  const t = { kind: "ask", phase: "Succeeded", steps: [], answer: { summary: "s", understood: "u", findings: [{ claim: "a", status: "suspected" }] } } as unknown as Task;
  assert.deepEqual(
    stages(t, []).map((s) => [s.key, s.label, s.state, s.note]),
    [
      ["understood", "Understood", "done", ""],
      ["causes", "What it found", "done", "1 suspected"],
      ["done", "Done", "done", ""],
    ],
  );
  // A reply reopens the task with its earlier answer: that answer is no stage.
  for (const phase of ["Pending", "Running", "WaitingForInput", "Failed"]) assert.deepEqual(stages({ ...t, phase } as Task, []), []);
  assert.deepEqual(stages({ ...t, answer: null }, []), []);
});

test("the depth reaches what lies above it; an unknown one is Summary", () => {
  assert.equal(reaches("raw", "evidence"), true);
  assert.equal(reaches("reasoning", "evidence"), false);
  assert.equal(reaches("summary", "summary"), true);
  assert.equal(depthOf("evidence"), "evidence");
  assert.equal(depthOf(null), "summary");
  assert.equal(depthOf("deep"), "summary");
});

test("a jump to a step opens Evidence on its task only", () => {
  assert.equal(depthFor("reasoning", "task-a", "task-a"), "evidence");
  // The next task opens at the kept depth: the jump stays with its task.
  assert.equal(depthFor("reasoning", "task-a", "task-b"), "reasoning");
  assert.equal(depthFor("raw", "task-a", "task-a"), "raw");
  assert.equal(depthFor("summary", "", ""), "summary");
});
