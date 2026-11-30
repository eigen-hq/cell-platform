// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { coalesce, newest, STALE, turns } from "../src/lib/newest.ts";

test("a poll from before a save cannot overwrite the reload after it", async () => {
  const guard = newest();
  let finishOld!: (v: string[]) => void;
  const oldPoll = guard(new Promise<string[]>((r) => (finishOld = r)));
  const reload = guard(Promise.resolve(["a"]));
  assert.deepEqual(await reload, ["a"]);
  finishOld(["a", "revoked-admin"]);
  assert.equal(await oldPoll, STALE);
});

test("an older poll that fails late does not count either; the newest error does", async () => {
  const guard = newest();
  let failOld!: (e: Error) => void;
  const oldPoll = guard(new Promise<string[]>((_, reject) => (failOld = reject)));
  await guard(Promise.resolve(["a"]));
  failOld(new Error("network"));
  assert.equal(await oldPoll, STALE);
  await assert.rejects(guard(Promise.reject(new Error("now"))), /now/);
});

test("reloads slower than the events run one at a time and end after the last event", async () => {
  let runs = 0;
  let at = 0;
  let lastStart = 0;
  const { run: load } = coalesce(async () => {
    assert.equal(at++, 0, "two reloads at once");
    runs++;
    lastStart = Date.now();
    await new Promise((r) => setTimeout(r, 30));
    at--;
  });
  let lastCall = 0;
  for (let i = 0; i < 20; i++) {
    void load();
    lastCall = Date.now();
    await new Promise((r) => setTimeout(r, 5));
  }
  await load();
  assert.ok(runs >= 2 && runs < 20, `runs ${runs}`);
  assert.ok(lastStart >= lastCall, "the last reload started before the last event");
});

test("a page that was left starts nothing it queued: the next page's answer stands", async () => {
  const guard = newest(); // one per view, as the task page has
  let shown = "";
  const page = (name: string, ms: number) =>
    coalesce(async () => {
      const v = await guard(new Promise<string>((r) => setTimeout(() => r(name), ms)));
      if (v !== STALE) shown = v;
    });
  const a = page("a", 30);
  void a.run();
  void a.run(); // an event while it loads
  a.stop(); // to the next task
  await page("b", 5).run();
  await new Promise((r) => setTimeout(r, 80));
  assert.equal(shown, "b");
});

test("a save answered after its drawer was closed or replaced leaves the open one alone", () => {
  const t = turns();
  const alice = t.open();
  assert.equal(t.current(alice), true);
  t.close(); // Cancel while Alice's save is under way
  const bob = t.open();
  assert.equal(t.current(alice), false);
  assert.equal(t.current(bob), true);
  t.close();
  assert.equal(t.current(bob), false);
});
