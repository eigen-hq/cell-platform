// A reading stopped while its voice is still coming stays stopped.
import { test } from "node:test";
import assert from "node:assert/strict";
import { reader, type Reading } from "../src/lib/readaloud.ts";

let plays = 0;
Object.assign(globalThis, {
  Audio: class {
    src: string;
    onended: (() => void) | null = null;
    constructor(src: string) {
      this.src = src;
    }
    async play() {
      plays++;
    }
    pause() {}
  },
});
Object.assign(URL, { createObjectURL: () => "blob:voice", revokeObjectURL() {} });
const tick = () => new Promise((r) => setTimeout(r, 0));

/** A reader whose voice comes when the test says so. */
function start() {
  const asks: Array<{ signal: AbortSignal; resolve(b: Blob): void; reject(e: Error): void }> = [];
  let last: Reading = { playing: false, fetching: false, failed: "" };
  const r = reader(
    (_, signal) => new Promise<Blob>((resolve, reject) => asks.push({ signal, resolve, reject })),
    (s) => (last = s),
  );
  return { r, asks, now: () => last };
}

test("a voice that comes after hush is not played", async () => {
  plays = 0;
  const { r, asks, now } = start();
  void r.toggle("hello");
  r.hush();
  assert.ok(asks[0]!.signal.aborted, "hush cancels the request");
  asks[0]!.resolve(new Blob(["wav"]));
  await tick();
  assert.equal(plays, 0);
  assert.deepEqual(now(), { playing: false, fetching: false, failed: "" });
});

test("a request that fails after hush shows no failure", async () => {
  const { r, asks, now } = start();
  void r.toggle("hello");
  r.hush();
  asks[0]!.reject(new Error("aborted"));
  await tick();
  assert.deepEqual(now(), { playing: false, fetching: false, failed: "" });
});

test("a stopped request leaves the next one alone", async () => {
  const { r, asks, now } = start();
  void r.toggle("old task");
  r.hush();
  void r.toggle("new task");
  asks[0]!.reject(new Error("aborted"));
  await tick();
  assert.deepEqual(now(), { playing: false, fetching: true, failed: "" });
});
