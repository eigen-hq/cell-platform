// The audit log's filter and export. An export reads every page of its
// period with the period and filter it started with, so a pick made while
// it runs changes neither its rows nor its file.
import type { components } from "./api/schema";
import { csv } from "./csv.ts";

type Action = components["schemas"]["Action"];
type Page = components["schemas"]["ActionPage"];
export type Filter = "all" | "person" | "agent" | "operator" | "machine" | "failed" | "security";

export const fits = (a: Action, f: Filter) =>
  f === "all"
    ? true
    : f === "failed"
      ? a.outcome === "failed" || a.outcome === "rolledBack"
      : f === "security"
        ? !!a.security || a.action === "warnAdmins"
        : a.actorKind === f;

/** The CSV of every action since a time that fits the filter, and its file name. */
export async function auditCsv(read: (since: string, before?: string) => Promise<Page>, since: string, filter: Filter, now = new Date()) {
  const name = `audit-${since.slice(0, 10)}-to-${now.toISOString().slice(0, 10)}.csv`;
  const rows: string[][] = [];
  let before: string | undefined;
  do {
    const p = await read(since, before);
    for (const a of p.actions) {
      if (fits(a, filter)) rows.push([a.id, a.startedAt, a.endedAt ?? "", a.actorKind, a.actor, a.action, a.targets.join(" "), a.task ?? "", a.outcome ?? "", a.detail ?? ""]);
    }
    before = p.next;
  } while (before);
  return { name, body: csv([["id", "started", "ended", "actor kind", "actor", "action", "targets", "task", "outcome", "detail"], ...rows]) };
}

// createUser reads "Create user"; what the operator ran (update) and an
// unnamed call (POST /v0/...) stay as they are.
export const said = (action: string) =>
  /^[a-z][A-Za-z]*$/.test(action) ? action.replace(/[A-Z]/g, (x) => ` ${x.toLowerCase()}`).replace(/^./, (x) => x.toUpperCase()) : action;
export const who = (a: Action) => (a.actorKind === "operator" ? "Operator" : a.actor);
export const failed = (a: Action) => a.outcome === "failed" || a.outcome === "rolledBack";

/** The markers of actions on a chart (E-311): an agent's in its color, a failed one as needing a look. */
export const marksOf = (actions: Action[] | undefined) =>
  (actions ?? []).map((a) => ({
    at: Date.parse(a.startedAt),
    label: `${said(a.action)} by ${who(a)}`,
    tone: failed(a) ? ("warn" as const) : a.actorKind === "agent" ? ("agent" as const) : ("plain" as const),
  }));
