// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { listed, prefill } from "../src/lib/prices.ts";

const list = { anthropic: { "claude-x": { input: 3, output: 15 } }, openai: { "gpt-y": { input: 2.5, output: 10 } } };

test("a model is found by its name or by the name without its date", () => {
  assert.deepEqual(listed(list, "anthropic", "claude-x"), { input: 3, output: 15 });
  assert.deepEqual(listed(list, "anthropic", "claude-x-20251001"), { input: 3, output: 15 });
  assert.equal(listed(list, "anthropic", "gpt-y"), undefined);
  assert.equal(listed(undefined, "anthropic", "claude-x"), undefined);
});

test("prefill fills only empty prices, in US dollars", () => {
  const form = () => ({ "claude-x": { input: null as number | null, output: null as number | null }, "gpt-y": { input: null, output: null }, set: { input: 1, output: 2 } });
  const f = form();
  assert.deepEqual(prefill(f, "usd", list, "anthropic"), ["claude-x"]);
  assert.deepEqual(f["claude-x"], { input: 3, output: 15 });
  assert.deepEqual(f.set, { input: 1, output: 2 });
  const own = { "claude-x": { input: 9 as number | null, output: null as number | null } };
  assert.deepEqual(prefill(own, "USD", list, "anthropic"), []);
  assert.deepEqual(own["claude-x"], { input: 9, output: null });
  assert.deepEqual(prefill(form(), "EUR", list, "anthropic"), []);
});
