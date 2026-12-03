// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { backupOf, checkLine, deciders, checkState, ended, groupsOf, headline, onFail, open, people, reading, safety, steps, tally, trail, withChange, type Change } from "../src/lib/change.ts";

const base = { name: "c", app: "forgejo", requester: { kind: "Human", name: "a" }, reason: "", risk: "medium", approval: { required: true, at: null }, phase: "WaitingForApproval", createdAt: "", startedAt: null, finishedAt: null } as const;

test("headline says what the change does", () => {
  assert.equal(headline({ ...base, action: "update", patch: { version: "11.0.1" } }, "Code"), "Update Code to 11.0.1");
  assert.equal(headline({ ...base, action: "update", patch: { access: { groups: ["x"] } } }, "Code"), "Change who can open Code");
  assert.equal(headline({ ...base, action: "update", patch: { access: { ports: [] } } }, "Code"), "Change the ports of Code");
  assert.equal(headline({ ...base, action: "update", patch: { version: "1", replicas: 2 } }, "Code"), "Change the settings of Code");
  assert.equal(headline({ ...base, action: "remove", patch: null, deleteData: true }, "Code"), "Remove Code and delete its data");
  assert.equal(headline({ ...base, action: "install", patch: {} }, "Code"), "Install Code");
});

test("groupsOf reads the groups a change sets, deduplicated", () => {
  assert.deepEqual(groupsOf({ ...base, action: "install", patch: { access: { groups: ["a", "a", "b"] } } }), ["a", "b"]);
  assert.equal(groupsOf({ ...base, action: "update", patch: { version: "1" } }), undefined);
  assert.equal(groupsOf({ ...base, action: "remove", patch: null }), undefined);
});

test("a restore names its backup", () => {
  assert.equal(backupOf({ ...base, action: "restore", patch: null, restores: "memos-x7k2p" }), "memos-x7k2p");
  assert.equal(backupOf({ ...base, action: "restore", patch: null }), "the newest backup");
});

test("people and trail tell how a change went", () => {
  const rolled = { ...base, action: "update", patch: { version: "2" }, phase: "RolledBack", approval: { required: true, decision: "Approved", by: "lena", at: "" } } as const;
  assert.equal(people(rolled), "asked for by a, approved by lena");
  assert.deepEqual(trail(rolled).map((s) => `${s.step}:${s.state}`), ["Backup:done", "Apply the change:done", "Health check:failed", "Rolled back:done"]);
  assert.equal(ended(rolled).label, "Rolled back");
  assert.equal(people({ ...base, requester: { kind: "Agent", name: "ops" }, action: "update", patch: null }), "proposed by ops");
  assert.ok(trail({ ...base, action: "remove", patch: null, phase: "Succeeded" }).every((s) => s.state === "done"));
  // No backup taken (nothing to back up): the step says so, it is not "done".
  assert.equal(trail({ ...base, action: "remove", patch: null, phase: "Succeeded", backup: "none" })[0]!.state, "skipped");
  assert.equal(trail({ ...rolled, backup: "none" })[0]!.state, "skipped");
});

test("a restart promises neither backup nor rollback", () => {
  const restart = { ...base, action: "restart", patch: null, risk: "low", phase: "Succeeded", backup: "none" } as const;
  assert.equal(headline(restart, "Code"), "Restart Code");
  assert.deepEqual(trail(restart).map((s) => `${s.step}:${s.state}`), ["Start new pods:done", "Health check:done", "Done:done"]);
  assert.doesNotMatch(safety(restart), /backup|roll(s)? back by itself/i);
});

test("a change is open from the moment the API accepts it until it ends", () => {
  for (const phase of ["", "Pending", "WaitingForApproval", "Running"]) assert.equal(open({ phase } as never), true, phase);
  for (const phase of ["Succeeded", "Failed", "RolledBack", "Rejected"]) assert.equal(open({ phase } as never), false, phase);
});

test("an accepted change counts before the next reload", () => {
  const restart = { ...base, name: "r", action: "restart" } as never;
  const list = withChange([{ ...base, name: "old", phase: "Succeeded" }] as never[], restart);
  assert.ok(list.some((c) => open(c) && c.action === "restart"));
  assert.equal(withChange(list, { ...base, name: "r", action: "restart", phase: "Running" } as never).filter((c) => c.name === "r").length, 1);
});

test("deciders says who decides what waits, as the API tells", () => {
  const mine = { ...base, action: "restart", patch: null, mayDecide: true } as never;
  const theirs = { ...base, action: "restart", patch: null, mayDecide: false } as never;
  assert.equal(deciders([mine, mine]), "you");
  assert.equal(deciders([theirs]), "an admin");
  assert.equal(deciders([mine, theirs]), "you or an admin");
});

test("checks read in plain units and say what a failure does", () => {
  const mem = { kind: "memoryBelow", max: 2 ** 30, for: 600, observed: 2 * 2 ** 30, before: 805306368, at: null } as const;
  const cpu = { kind: "cpuBelow", max: 500, for: 300, observed: null, before: null, at: null } as const;
  const rst = { kind: "noRestarts", for: 86400, observed: 1, before: null, at: null } as const;
  assert.equal(checkLine(mem), "Memory below 1 GB for 10 min");
  assert.equal(checkLine(cpu), "Processor below 0.5 cores for 5 min");
  assert.equal(checkLine(rst), "No restarts for 1 d");
  assert.equal(reading(mem), "Peak 2 GB, 768 MB before");
  assert.equal(reading(rst), "1 restart");
  assert.equal(reading(cpu), "");
  const update = { ...base, action: "update", patch: { version: "2" }, checks: [mem], checkedFrom: null } as unknown as Change;
  assert.deepEqual(steps(update), ["Backup", "Apply the change", "Health check", "Checks", "Done"]);
  assert.equal(onFail(update), "A check that fails within 15 minutes rolls the change back");
  assert.match(onFail({ ...update, action: "restart", checks: [rst] }), /fails the restart and opens a diagnose task; later, a failure opens a diagnose task/);
  assert.equal(onFail({ ...update, action: "remove" }), "");
  assert.equal(onFail({ ...update, checks: [] }), "");
  assert.equal(tally([{ ...mem, state: "Passed" }, { ...cpu, state: "Inconclusive" }, { ...rst, state: "Passed" }]), "2 passed, 1 inconclusive");
});

test("a failed check shows in the trail, not the health check", () => {
  const ran = (phase: string, state?: string, checkedFrom: string | null = "t") =>
    ({ ...base, action: "update", patch: { version: "2" }, phase, checkedFrom, checks: [{ kind: "noRestarts", for: 600, state, observed: null, before: null, at: null }] }) as unknown as Change;
  const at = (c: Change) => trail(c).map((s) => `${s.step}:${s.state}`);
  assert.deepEqual(at(ran("RolledBack", "Failed")), ["Backup:done", "Apply the change:done", "Health check:done", "Checks:failed", "Rolled back:done"]);
  // The health check failed: the checks never ran.
  assert.deepEqual(at(ran("RolledBack", undefined, null)), ["Backup:done", "Apply the change:done", "Health check:failed", "Rolled back:done"]);
  assert.deepEqual(at({ ...ran("Failed", "Failed"), action: "install" }), ["Check the manifest:done", "Install:done", "Health check:done", "Checks:failed"]);
  assert.deepEqual(at(ran("Running")), ["Backup:done", "Apply the change:done", "Health check:done", "Checks:open", "Done:open"]);
  assert.deepEqual(at(ran("Running", undefined, null)).map((s) => s.split(":")[1]), ["open", "open", "open", "open", "open"]);
  assert.equal(checkState(ran("Running"), ran("Running").checks[0]!).label, "Checking");
  assert.equal(checkState(ran("Succeeded"), ran("Succeeded").checks[0]!).label, "Watching");
  assert.equal(checkState(ran("RolledBack", undefined, null), ran("RolledBack").checks[0]!).label, "Did not run");
  assert.equal(checkState(ran("WaitingForApproval", undefined, null), ran("Running").checks[0]!).label, "To come");
  // An update going back after a failed check: no check runs on.
  const back = { ...ran("Running", "Failed"), restore: "c-rollback" } as Change;
  assert.deepEqual(at(back), ["Backup:done", "Apply the change:done", "Health check:done", "Checks:failed", "Rolling back:open"]);
  assert.equal(checkState(back, { ...back.checks[0]!, state: undefined }).label, "Did not run");
  // A change that changed nothing: its checks never started.
  assert.deepEqual(at(ran("Succeeded", undefined, null)), ["Backup:done", "Apply the change:done", "Health check:done", "Checks:skipped", "Done:done"]);
  assert.equal(checkState(ran("Succeeded", undefined, null), ran("Succeeded").checks[0]!).label, "Did not run");
});
