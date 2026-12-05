// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { plain, prose, type Known } from "../src/lib/prose.ts";

const known: Known[] = [
  { text: "Forgejo", kind: "app", name: "forgejo" },
  { text: "Paperless-ngx", kind: "app", name: "paperless" },
  { text: "forgejo-update-3fd8", kind: "change", name: "forgejo-update-3fd8" },
];

test("paragraphs, lists and marks become blocks", () => {
  assert.deepEqual(prose("The **cause**: `OOMKilled`.\n\n- one\n- two\n  goes **on**\n1. first"), [
    { t: "p", parts: [{ t: "text", v: "The " }, { t: "bold", parts: [{ t: "text", v: "cause" }] }, { t: "text", v: ": " }, { t: "code", v: "OOMKilled" }, { t: "text", v: "." }] },
    { t: "ul", items: [[{ t: "text", v: "one" }], [{ t: "text", v: "two\n  goes " }, { t: "bold", parts: [{ t: "text", v: "on" }] }]] },
    { t: "ol", items: [[{ t: "text", v: "first" }]], start: 1 },
  ]);
});

test("known names link at their first mention, steps always", () => {
  const [p] = prose("Forgejo ran forgejo-update-3fd8 [step 4], not step 5; Forgejo is fine, Paperless-ngx too. A forgejo word stays.", known);
  assert.deepEqual(p, {
    t: "p",
    parts: [
      { t: "app", v: "Forgejo", name: "forgejo" },
      { t: "text", v: " ran " },
      { t: "change", v: "forgejo-update-3fd8", name: "forgejo-update-3fd8" },
      { t: "text", v: " " },
      { t: "step", v: "step 4", n: 4 },
      { t: "text", v: ", not step 5; " },
      { t: "text", v: "Forgejo" },
      { t: "text", v: " is fine, " },
      { t: "app", v: "Paperless-ngx", name: "paperless" },
      { t: "text", v: " too. A forgejo word stays." },
    ],
  });
});

test("plain drops the marks", () => {
  assert.equal(plain("The **cause** is `x`.\n- a"), "The cause is x.\n\na");
  assert.equal(plain("Skips `**/node_modules/**`."), "Skips **/node_modules/**.");
  assert.equal(plain("**Skips `**/cache/**` now.**"), "Skips **/cache/** now.");
  assert.equal(plain("3. a\n4. b"), "3. a\n4. b");
});

test("names link inside bold, and a title two apps share stays text", () => {
  const twins: Known[] = [...known, { text: "Wiki", kind: "app", name: "wiki-a" }, { text: "Wiki", kind: "app", name: "wiki-b" }];
  assert.deepEqual(prose("**Forgejo failed [step 4].** Wiki too.", twins), [
    {
      t: "p",
      parts: [
        { t: "bold", parts: [{ t: "app", v: "Forgejo", name: "forgejo" }, { t: "text", v: " failed " }, { t: "step", v: "step 4", n: 4 }, { t: "text", v: "." }] },
        { t: "text", v: " Wiki too." },
      ],
    },
  ]);
});

test("a numbered list split by a blank line goes on counting", () => {
  assert.deepEqual(prose("1. a\n\n2. b").map((b) => (b.t === "ol" ? b.start : 0)), [1, 2]);
});

test("a code span that is a known name or a step links", () => {
  assert.deepEqual(prose("`forgejo-update-3fd8` and `[step 2]` ran `ls -la`.", known)[0], {
    t: "p",
    parts: [
      { t: "change", v: "forgejo-update-3fd8", name: "forgejo-update-3fd8" },
      { t: "text", v: " and " },
      { t: "step", v: "step 2", n: 2 },
      { t: "text", v: " ran " },
      { t: "code", v: "ls -la" },
      { t: "text", v: "." },
    ],
  });
});

test("a line break in a paragraph stays, also inside a command", () => {
  assert.deepEqual(prose("Run `a \\\n  b` now."), [{ t: "p", parts: [{ t: "text", v: "Run " }, { t: "code", v: "a \\\n  b" }, { t: "text", v: " now." }] }]);
});

test("a command in a list item keeps its lines and indentation", () => {
  const [l] = prose("- Run `cat <<EOF\n  a:\n    b: 1\n  EOF`");
  assert.deepEqual(l, { t: "ul", items: [[{ t: "text", v: "Run " }, { t: "code", v: "cat <<EOF\n  a:\n    b: 1\n  EOF" }]] });
});

test("a command over several lines stays one code span", () => {
  const cmd = "cat <<EOF\nenv:\n- DEBUG=1\n\n  b: 2\nEOF";
  assert.deepEqual(prose(`Run \`${cmd}\` once.`), [{ t: "p", parts: [{ t: "text", v: "Run " }, { t: "code", v: cmd }, { t: "text", v: " once." }] }]);
});

test("spans pair in order: a list with code on each line stays a list, and a heredoc after a filename stays whole", () => {
  assert.equal(prose("- a `1`, b\n- c `2`\n- d")[0]!.t === "ul" && (prose("- a `1`, b\n- c `2`\n- d")[0] as { items: unknown[] }).items.length, 3);
  const cmd = "cat <<EOF\n- x\n\nEOF";
  const [p] = prose(`Write \`a.yaml\` with \`${cmd}\`.`);
  assert.deepEqual(p, { t: "p", parts: [{ t: "text", v: "Write " }, { t: "code", v: "a.yaml" }, { t: "text", v: " with " }, { t: "code", v: cmd }, { t: "text", v: "." }] });
});
