// The audit log's export, with a slow fake API.
import { test } from "node:test";
import assert from "node:assert/strict";
import { auditCsv, type Filter } from "../src/lib/audit.ts";

const act = (id: string, actorKind: "person" | "agent" | "operator", outcome?: "succeeded" | "failed") => ({
  id, actorKind, actor: actorKind === "operator" ? "cell-operator" : "alice", action: "createUser", targets: ["user/bob"], startedAt: "2026-11-29T10:00:00Z", outcome,
});

test("an export reads every page with the period and filter it started with", async () => {
  const pages: Record<string, { actions: ReturnType<typeof act>[]; next?: string }> = {
    "": { actions: [act("4", "person"), act("3", "agent")], next: "3" },
    "3": { actions: [act("2", "person", "failed"), act("1", "operator")] },
  };
  const asked: string[] = [];
  let since = "2026-11-23T00:00:00.000Z";
  let filter: Filter = "person";
  const done = auditCsv(
    async (from, before) => {
      asked.push(`${from} ${before ?? ""}`);
      since = "2026-09-01T00:00:00.000Z"; // the period and filter change while a page is on its way
      filter = "all";
      await new Promise((r) => setTimeout(r, 5));
      return pages[before ?? ""];
    },
    since,
    filter,
    new Date("2026-11-30T12:00:00Z"),
  );
  const { name, body } = await done;
  assert.deepEqual(asked, ["2026-11-23T00:00:00.000Z ", "2026-11-23T00:00:00.000Z 3"]);
  assert.equal(name, "audit-2026-11-23-to-2026-11-30.csv");
  const ids = body.trim().split("\n").slice(1).map((l) => l.split(",")[0]);
  assert.deepEqual(ids, ['"4"', '"2"']);
  assert.ok(since && filter); // changed, and not read by the export
});
