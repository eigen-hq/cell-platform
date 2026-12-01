// Live dictation: the recording as WAV, agreeing on what was said while it
// grows, and the dictated text in the box while the person edits it.
import { test } from "node:test";
import assert from "node:assert/strict";
import { Agreement, RATE, follow, wav, write } from "../src/lib/dictation.ts";

const s = (start: number, end: number, text: string) => ({ start, end, text });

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

test("the first pass waits for two seconds of speech", () => {
  const a = new Agreement();
  assert.equal(a.ready(1.5 * RATE), false);
  assert.equal(a.ready(2 * RATE), true);
});

test("a sentence written the same twice, with more after it, is done", () => {
  const a = new Agreement();
  assert.deepEqual(a.pass([s(0.4, 2.9, "Kannst du bitte prüfen, warum")], 3 * RATE), { done: "", growing: "Kannst du bitte prüfen, warum" });
  // Still the last sentence: it may go on.
  assert.deepEqual(a.pass([s(0.4, 5.9, "Kannst du bitte prüfen?")], 6 * RATE), { done: "", growing: "Kannst du bitte prüfen?" });
  assert.deepEqual(a.pass([s(0.4, 6.1, "Kannst du bitte prüfen?"), s(6.1, 6.9, "Schau dir")], 7 * RATE), {
    done: "Kannst du bitte prüfen?",
    growing: "Schau dir",
  });
  // The window starts after it, so it stays short.
  assert.equal(a.from, 6.1 * RATE);
  assert.equal(a.ready(8 * RATE), false);
  assert.equal(a.ready(8.1 * RATE), true);
});

test("case and punctuation may change; the newer writing counts", () => {
  const a = new Agreement();
  a.pass([s(0, 2, "schau dir die logs"), s(2, 3, "an")], 3 * RATE);
  assert.deepEqual(a.pass([s(0, 2, "Schau dir die Logs."), s(2, 4, "And")], 4 * RATE), { done: "Schau dir die Logs.", growing: "And" });
});

test("a sentence that changed is not done", () => {
  const a = new Agreement();
  a.pass([s(0, 2, "Schau dir die Loks"), s(2, 3, "an")], 3 * RATE);
  assert.deepEqual(a.pass([s(0, 2, "Schau dir die Logs"), s(2, 4, "an und")], 4 * RATE), { done: "", growing: "Schau dir die Logs an und" });
  assert.equal(a.from, 0);
});

test("the last pass makes everything done", () => {
  const a = new Agreement();
  a.pass([s(0, 2, "Schau dir")], 3 * RATE);
  assert.deepEqual(a.pass([s(0, 2, "Schau dir die Logs an."), s(2, 3, "Danke.")], 4 * RATE, true), { done: "Schau dir die Logs an. Danke.", growing: "" });
  assert.equal(a.from, 4 * RATE);
});

test("a window too long is cut even without agreement", () => {
  const a = new Agreement();
  assert.deepEqual(a.pass([s(0, 20.5, "one long sentence")], 21 * RATE), { done: "one long sentence", growing: "" });
  assert.equal(a.from, 20.5 * RATE);
  const b = new Agreement();
  assert.deepEqual(b.pass([s(0, 9, "one"), s(9, 18, "two"), s(18, 21, "three")], 21 * RATE), { done: "one two", growing: "three" });
  assert.equal(b.from, 18 * RATE);
});

test("a long window with nothing said keeps only its last second", () => {
  const a = new Agreement();
  a.pass([], 4 * RATE);
  assert.equal(a.from, 0);
  a.pass([], 6 * RATE);
  assert.equal(a.from, 5 * RATE);
});

test("drop forgets the words shown, not what was said after them", () => {
  const a = new Agreement();
  a.pass([s(0, 2, "Schau"), s(2, 2.5, "dir")], 3 * RATE);
  a.drop();
  assert.equal(a.from, 2.5 * RATE);
  assert.deepEqual(a.pass([s(0, 2, "Schau"), s(2, 3, "dir")], 6 * RATE), { done: "", growing: "Schau dir" });
  // After a sentence was done, up to the end of the growing words.
  const b = new Agreement();
  b.pass([s(0, 2, "One."), s(2, 3, "Two")], 4 * RATE);
  b.pass([s(0, 2, "One."), s(2, 3.5, "Two three")], 5 * RATE);
  b.drop();
  assert.equal(b.from, 3.5 * RATE);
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
