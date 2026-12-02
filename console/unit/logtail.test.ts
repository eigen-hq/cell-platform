// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { addPiece, lineOf, logQuery } from "../src/lib/logtail.ts";

test("a line cut between pieces comes out whole, once", () => {
  let s = addPiece([], "", "one\ntw");
  assert.deepEqual(s, { lines: ["one"], rest: "tw" });
  s = addPiece(s.lines, s.rest, "o\r\nthree\n");
  assert.deepEqual(s, { lines: ["one", "two", "three"], rest: "" });
  assert.equal(addPiece(s.lines, s.rest, "fou").lines, s.lines, "no new line, the same list");
});

test("only the newest lines stay", () => {
  const s = addPiece(["a", "b"], "", "c\nd\n", 3);
  assert.deepEqual(s.lines, ["b", "c", "d"]);
});

test("a line splits into its time and text; warnings stand out", () => {
  assert.deepEqual(lineOf("2026-12-01T09:14:03.120Z ERROR [vaultwarden::config] bad"), { time: "09:14:03", text: "ERROR [vaultwarden::config] bad", warn: true });
  assert.deepEqual(lineOf("[2026-12-01 09:14:03] INFO served 200"), { time: "09:14:03", text: "INFO served 200", warn: false });
  assert.deepEqual(lineOf("no time here, 0 errors"), { time: "", text: "no time here, 0 errors", warn: false });
  assert.equal(lineOf("written to stderr").warn, false);
});

test("a log is read again with the step's time window and filter", () => {
  assert.deepEqual(logQuery({ name: "wiki", pod: "wiki-0", tail: "50", since: "2026-12-01T09:00:00Z", contains: "timeout", previous: "true" }), {
    pod: "wiki-0",
    tail: 50,
    since: "2026-12-01T09:00:00Z",
    contains: "timeout",
    previous: true,
  });
  assert.deepEqual(logQuery({ name: "wiki", tail: "x", previous: "no" }), {});
});
