// Live dictation: the recording as WAV, agreeing on what was said while it
// grows, and the dictated text at the end of the box while the person edits.
import { test } from "node:test";
import assert from "node:assert/strict";
import { Agreement, RATE, append, edit, wav } from "../src/lib/dictation.ts";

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

test("append writes the words at the end of the box", () => {
  // Into an empty box: the growing words.
  assert.deepEqual(append("", "", "", "Why did"), { put: "Why did", tail: "Why did" });
  // After a word a space before them; after a new line none.
  assert.deepEqual(append("Hello", "", "", "there"), { put: " there", tail: " there" });
  assert.deepEqual(append("Hi\n", "", "", "you"), { put: "you", tail: "you" });
  // The same growing words again: the end stays as it is.
  assert.deepEqual(append("Hello there", " there", "", "there"), { put: " there", tail: " there" });
  // A sentence is done: it replaces the growing words, the next ones grow after it.
  assert.deepEqual(append("Hello there", " there", "there, Ops.", "Look"), { put: " there, Ops. Look", tail: " Look" });
  // The growing words are done as they stand: the same text, nothing grows any more.
  assert.deepEqual(append("Hello there", " there", "there", ""), { put: " there", tail: "" });
  // Nothing heard: the growing words go.
  assert.deepEqual(append("Hello there", " there", "", ""), { put: "", tail: "" });
});

test("edit keeps track of the dictated text while the person types", () => {
  // "Hi" typed, " there you" dictated, " you" still growing.
  const old = "Hi there you";
  // Before it: it stays as it is.
  assert.deepEqual(edit(10, 4, old, "Hii there you", 3), { said: 10, took: false });
  // In its done part: it grows with the edit.
  assert.deepEqual(edit(10, 4, old, "Hi theere you", 6), { said: 11, took: false });
  // In the growing words or after them: those are the person's now.
  assert.deepEqual(edit(10, 4, old, "Hi there yoou", 11), { said: 11, took: true });
  assert.deepEqual(edit(10, 4, old, "Hi there you!", 13), { said: 11, took: true });
  // A cut from before it into it: what is left of it.
  assert.deepEqual(edit(10, 4, old, "Here you", 1), { said: 7, took: false });
  // Nothing dictated yet: nothing to track.
  assert.deepEqual(edit(0, 0, "Hi", "Hi!", 3), { said: 0, took: false });
});
