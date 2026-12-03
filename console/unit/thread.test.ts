// Unit checks of the conversation view of a transcript.
import { test } from "node:test";
import assert from "node:assert/strict";
import { detail, humanize, turns } from "../src/lib/thread.ts";

const text = (t: string) => [{ mediaType: "text/plain" as const, text: t }];
const at = (s: number) => new Date(Date.UTC(2026, 11, 3, 10, 0, s)).toISOString();

test("tool names read as words", () => {
  assert.equal(humanize("getAppLogs"), "Get app logs");
  assert.equal(humanize("list_pods"), "List pods");
  assert.equal(humanize("callMCPTool"), "Call MCP tool");
  assert.equal(detail('{"name":"nextcloud","previous":true}'), "nextcloud");
  assert.equal(detail("not json"), "");
});

test("a transcript splits into turns at each person's message", () => {
  const items = [
    { type: "message", role: "user", parts: text("Why does the wiki refuse edits?") },
    { type: "reasoning", text: "The pods say more." },
    { type: "function_call", callId: "a", name: "listPods", arguments: '{"name":"wiki"}' },
    { type: "function_call_output", callId: "a", output: "[step 1]\n[]" },
    { type: "function_call", callId: "q", name: "ask", arguments: '{"question":"Which page?","options":["On call","Home"]}' },
    { type: "function_call_output", callId: "q", output: "Asked; the reply comes as the next message." },
    { type: "message", role: "user", name: "anna", parts: text("On call") },
    { type: "message", role: "user", parts: text("Your last turn was cut off") },
    { type: "function_call", callId: "b", name: "getApp", arguments: '{"name":"wiki"}' },
    { type: "function_call_output", callId: "b", output: "ERROR no tool getApp" },
    { type: "function_call", callId: "x", name: "answer", arguments: '{"summary":"Bad"}' },
    { type: "function_call_output", callId: "x", output: "ERROR not recorded: a later answer of this turn replaced it" },
    { type: "function_call", callId: "y", name: "answer", arguments: '{"summary":"The page is locked."}' },
    { type: "function_call_output", callId: "y", output: "Recorded." },
    { type: "message", role: "user", name: "anna", parts: text("Thanks") },
    { type: "message", role: "assistant", parts: text("Glad to help.") },
  ] as const;
  const got = turns(items.map((item, seq) => ({ seq, at: at(seq), item: item as never })));
  assert.equal(got.length, 3);
  assert.equal(got[0].from?.first, true);
  assert.deepEqual(got[0].steps.map((s) => s.kind), ["thought", "call"]);
  const call = got[0].steps[1];
  assert.ok(call.kind === "call" && call.step === 1 && call.output === "[]" && call.label === "List pods" && call.detail === "wiki");
  assert.deepEqual(got[0].outcome, { kind: "ask", text: "Which page?", options: ["On call", "Home"] });
  assert.equal(got[1].from?.by, "anna");
  assert.deepEqual(got[1].steps.map((s) => s.kind), ["note", "call"]);
  assert.ok(got[1].steps[1].kind === "call" && got[1].steps[1].failed);
  assert.deepEqual(got[1].outcome, { kind: "answer", text: "The page is locked." });
  assert.deepEqual(got[2].outcome, { kind: "text", text: "Glad to help." });
  assert.equal(got[2].steps.length, 0);
});
