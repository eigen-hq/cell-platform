// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { suggest } from "../src/lib/suggest.ts";

const NOW = Date.parse("2026-12-04T12:00:00Z");
const ago = (h: number) => new Date(NOW - h * 3600_000).toISOString();
const app = (name: string, up = true) => ({ name, phase: "Ready", conditions: [{ type: "Ready", status: up ? "True" : "False" }] }) as never;
const change = (app: string, phase: string, h = 2) => ({ app, phase, createdAt: ago(h), finishedAt: ago(h) }) as never;
const node = (name: string, used: number, ready = true) => ({ name, ready, disk: 100, diskUsed: used }) as never;
const title = (n: string) => n[0]!.toUpperCase() + n.slice(1);
const texts = (s: { text: string }[]) => s.map((x) => x.text);

test("trouble comes first, then what waits, then the latest work", () => {
  const s = suggest({ apps: [app("wiki", false), app("chat")], changes: [change("chat", "RolledBack"), change("wiki", "WaitingForApproval")], nodes: [node("m1", 90)], title, now: NOW });
  assert.deepEqual(texts(s), ["Why does Wiki not answer?", "Why did the last Chat change fail?", "What fills m1?"]);
});

test("a calm cell gets questions about its latest work and its room", () => {
  const s = suggest({ apps: [app("wiki")], changes: [change("wiki", "Succeeded", 3), change("wiki", "Succeeded", 400)], nodes: [node("m1", 65), node("m2", 10)], title, now: NOW });
  assert.deepEqual(texts(s), ["Did the last Wiki change work?", "What fills m1?", "Which machine has room for a new app?"]);
});

test("a question asked in the last day is not suggested again", () => {
  const tasks = [{ input: "Did the last Wiki change work? ", createdAt: ago(5) }, { input: "What fills m1?", createdAt: ago(48) }] as never[];
  const s = suggest({ apps: [app("wiki")], changes: [change("wiki", "Succeeded")], nodes: [node("m1", 65)], tasks, title, now: NOW });
  assert.deepEqual(texts(s), ["What fills m1?", "Which machine works hardest?", "What should I look at today?"]);
});

test("a missing backup target and a failed backup are asked about", () => {
  const backups = [{ app: "wiki", phase: "Completed", createdAt: ago(30) }, { app: "wiki", phase: "Failed", createdAt: ago(6) }] as never[];
  const s = suggest({ apps: [app("wiki")], changes: [], backups, target: false, title, now: NOW });
  assert.deepEqual(texts(s).slice(0, 2), ["Why did the backup of Wiki fail?", "Where should the backups go?"]);
});

test("a failed change an applied one followed is not asked about", () => {
  const s = suggest({ apps: [app("chat")], changes: [change("chat", "Failed", 5), change("chat", "Succeeded", 2)], title, now: NOW });
  assert.deepEqual(texts(s)[0], "Did the last Chat change work?");
});

test("a change that failed after an applied one is asked about alone", () => {
  const s = suggest({ apps: [app("wiki")], changes: [change("wiki", "Succeeded", 5), change("wiki", "RolledBack", 2)], title, now: NOW });
  assert.deepEqual(texts(s), ["Why did the last Wiki change fail?", "What should I look at today?"]);
  assert.equal(s[0]!.app, "wiki");
});

test("a failure asked about makes room for the next one", () => {
  const tasks = [{ input: "Why did the last Chat change fail?", createdAt: ago(1) }] as never[];
  const s = suggest({ apps: [app("chat"), app("wiki")], changes: [change("wiki", "Failed", 6), change("chat", "Failed", 2)], tasks, title, now: NOW });
  assert.equal(texts(s)[0], "Why did the last Wiki change fail?");
});

test("a change of an app the cell no longer has is asked about cell-wide", () => {
  const s = suggest({ apps: [app("wiki")], changes: [change("chat", "Failed", 2)], title, now: NOW });
  assert.deepEqual(s[0], { text: "Why did the last Chat change fail?", icon: "changes" });
});
