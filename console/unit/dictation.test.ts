// Live dictation: cutting speech at pauses, the recording as WAV, and the
// dictated text in the box while the person edits it.
import { test } from "node:test";
import assert from "node:assert/strict";
import { Cutter, RATE, down, follow, wav, write } from "../src/lib/dictation.ts";

const batch = (level: number, seconds = 0.1) => new Float32Array(Math.round(seconds * RATE)).fill(level);
const feed = (c: Cutter, level: number, seconds: number) => {
  for (let i = 0; i < Math.round(seconds * 10); i++) c.push(batch(level));
};
const loud = 0.2;
const hush = 0.001;

test("down averages to the speech model's rate", () => {
  assert.deepEqual([...down(Float32Array.of(1, 2, 3, 4, 5, 6), 3 * RATE)], [2, 5]);
  const same = Float32Array.of(1, 2);
  assert.equal(down(same, RATE), same);
});

test("wav is 16-bit mono PCM at the given rate", async () => {
  const blob = wav([Float32Array.of(0, 0.5), Float32Array.of(-1, 2)]);
  assert.equal(blob.type, "audio/wav");
  const v = new DataView(await blob.arrayBuffer());
  const tag = (o: number) => String.fromCharCode(...new Uint8Array(v.buffer, o, 4));
  assert.deepEqual([tag(0), tag(8), tag(12), tag(36)], ["RIFF", "WAVE", "fmt ", "data"]);
  assert.equal(v.getUint32(4, true), 36 + 8);
  assert.deepEqual([v.getUint16(20, true), v.getUint16(22, true), v.getUint32(24, true), v.getUint16(34, true)], [1, 1, RATE, 16]);
  assert.equal(v.getUint32(40, true), 8);
  assert.deepEqual([0, 1, 2, 3].map((i) => v.getInt16(44 + 2 * i, true)), [0, 16383, -32767, 32767]);
});

test("silence before speech keeps only a short lead", () => {
  const c = new Cutter();
  feed(c, hush, 3);
  assert.equal(c.pieces.length, 1);
  assert.equal(c.open.voiced, false);
  assert.ok(c.open.length <= 0.5 * RATE, `lead ${c.open.length}`);
});

test("a pause of a second ends a piece; shorter ones do not", () => {
  const c = new Cutter();
  feed(c, hush, 0.5);
  feed(c, loud, 2);
  feed(c, hush, 0.6);
  feed(c, loud, 1);
  assert.equal(c.pieces.length, 1);
  feed(c, hush, 1);
  assert.equal(c.pieces.length, 2);
  const [done, open] = c.pieces;
  assert.ok(done.closed && done.voiced);
  assert.ok(done.length >= 4.6 * RATE && done.length <= 5.1 * RATE, `piece ${done.length / RATE} s`);
  assert.equal(done.length, done.parts.reduce((n, p) => n + p.length, 0));
  assert.ok(!open.closed && !open.voiced && open.length === 0);
});

test("long speech is cut at its quietest moment, and the rest goes on", () => {
  const c = new Cutter();
  feed(c, loud, 13);
  feed(c, 0.05, 0.1); // a breath, too short to end the piece
  feed(c, loud, 2);
  assert.equal(c.pieces.length, 2);
  const [done, open] = c.pieces;
  assert.equal(done.length, 13 * RATE);
  assert.ok(open.voiced && !open.closed);
  assert.equal(done.length + open.length, 15.1 * RATE);
});

test("end closes what was said, reset drops it", () => {
  const c = new Cutter();
  feed(c, loud, 1);
  c.end();
  assert.equal(c.pieces.length, 2);
  assert.ok(c.pieces[0].closed);
  c.end(); // nothing said since: nothing to close
  assert.equal(c.pieces.length, 2);
  c.reset();
  assert.equal(c.pieces.length, 1);
  assert.equal(c.open.length, 0);
});

test("write puts dictated text between what is around it", () => {
  // Into an empty box: the growing text fills the range.
  assert.deepEqual(write("", { start: 0, end: 0 }, "", "Why did"), { put: "Why did", range: { start: 0, end: 7 } });
  // After a word: a space before it.
  assert.deepEqual(write("Hello", { start: 5, end: 5 }, "", "there"), { put: " there", range: { start: 5, end: 11 } });
  // A piece is done: it moves before the range, the next one grows in it.
  const v = "Hello there";
  assert.deepEqual(write(v, { start: 5, end: 11 }, "there, Ops.", "Look"), { put: " there, Ops. Look", range: { start: 17, end: 22 } });
  // Before text: a space after it, kept inside the range.
  assert.deepEqual(write("Hi .", { start: 3, end: 3 }, "", "you"), { put: "you ", range: { start: 3, end: 7 } });
  assert.deepEqual(write("Hi end", { start: 3, end: 3 }, "you", ""), { put: "you ", range: { start: 7, end: 7 } });
  // Nothing heard: the range empties.
  assert.deepEqual(write("Hello there", { start: 5, end: 11 }, "", ""), { put: "", range: { start: 5, end: 5 } });
});

test("follow moves the range with edits around it and gives up inside it", () => {
  const r = { start: 4, end: 7 }; // "foo bar": "bar" grows
  assert.deepEqual(follow(r, "foo bar", "fooo bar", 4), { start: 5, end: 8 });
  assert.deepEqual(follow(r, "foo bar", "fo bar", 2), { start: 3, end: 6 });
  assert.deepEqual(follow(r, "foo bar", "foo bar!", 8), r);
  assert.equal(follow(r, "foo bar", "foo bxar", 6), null);
  // A letter typed just before the range, the same as its first one.
  assert.deepEqual(follow(r, "foo bar", "foo bbar", 5), { start: 5, end: 8 });
  // Backspace on one of two equal letters, then a forward delete.
  assert.deepEqual(follow({ start: 3, end: 3 }, "foo", "fo", 1), { start: 2, end: 2 });
  assert.deepEqual(follow(r, "foo bar", "fo bar", 1), { start: 3, end: 6 });
  // Typing at the end of an empty range: the next words come after it.
  assert.deepEqual(follow({ start: 3, end: 3 }, "foo", "foo!", 4), { start: 4, end: 4 });
});
