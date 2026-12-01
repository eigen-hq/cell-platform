// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { asStored, bytes, opens, storedBody, textOf, trimSpace, utf8 } from "../src/lib/text.ts";

const ok = { ok: true, status: 200 };
const bad = { ok: false, status: 404 };

test("an empty log is empty text, not an error", () => {
  assert.equal(textOf({ data: undefined, response: ok }), "");
  assert.equal(textOf({ data: "a\nb", response: ok }), "a\nb");
});

test("errors keep the API's message, parsed or not", () => {
  assert.throws(() => textOf({ error: { error: "no pod of app notes" }, response: bad }), /no pod of app notes/);
  assert.throws(() => textOf({ error: '{"error":"container has no previous run"}', response: bad }), /container has no previous run/);
  assert.throws(() => textOf({ error: "gateway down", response: bad }), /gateway down/);
  assert.throws(() => textOf({ error: undefined, response: bad }), /HTTP 404/);
});

test("a body counts as the API stores it", () => {
  // The NUL becomes three bytes, so the form shows what the API refuses.
  assert.equal(bytes(storedBody("a".repeat(19999) + "\0")), 20002);
  assert.equal(storedBody(" \u0085x\ufeff\n"), "x\ufeff");
  assert.equal(trimSpace("\u3000a b\u2029"), "a b");
  // Long white space inside takes no longer than once through.
  assert.equal(trimSpace("a" + " ".repeat(200000) + "b").length, 200002);
  // A file's trailing newlines are not sent: escaped, they would pass the API's limit of a request.
  assert.deepEqual(asStored({ title: " Notes ", body: "x\0" + "\n".repeat(540000), ref: " " }), { title: "Notes", body: "x\ufffd", ref: "" });
  // A link the API took stays as it is when the title changes.
  const ref = "https://[fe80::1%25en0]/";
  assert.equal(asStored({ title: "New title", body: "", ref }).ref, ref);
});

test("a link opens only when the browser can parse it", () => {
  assert.equal(opens("https://example.com/a?b#c"), "https://example.com/a?b#c");
  // The API takes an IPv6 zone; the browser's URL parser does not.
  for (const ref of [undefined, "", "https://[fe80::1%25en0]/", "javascript:alert(1)"]) assert.equal(opens(ref), undefined);
});

test("a file loads only as UTF-8 text", async () => {
  assert.equal(await utf8(new File([new Uint8Array([0x43, 0x61, 0x66, 0xc3, 0xa9])], "utf8.txt")), "Caf\u00e9");
  // Café in Windows-1252.
  await assert.rejects(utf8(new File([new Uint8Array([0x43, 0x61, 0x66, 0xe9])], "ansi.txt")), /^Error: ansi.txt is no UTF-8 text/);
});
