// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { backupOf, deciders, ended, groupsOf, headline, open, people, safety, trail, withChange } from "../src/lib/change.ts";

const base = { name: "c", app: "forgejo", requester: { kind: "Human", name: "a" }, reason: "", risk: "medium", approval: { required: true, at: null }, phase: "WaitingForApproval", createdAt: "", startedAt: null, finishedAt: null } as const;

test("headline says what the change does", () => {
  assert.equal(headline({ ...base, action: "update", patch: { version: "11.0.1" } }, "Code"), "Update Code to 11.0.1");
  assert.equal(headline({ ...base, action: "update", patch: { access: { groups: ["x"] } } }, "Code"), "Change who can open Code");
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
