// A task's transcript as a conversation: each message of a person opens a
// turn, the agent's calls and thoughts are its work, and its answer or
// question ends it.
import type { components } from "./api/schema";

type Entry = components["schemas"]["TranscriptEntry"];

export type Sent = { id: string; name: string; mediaType: string };
export type Step =
  | { kind: "call"; at: string; name: string; label: string; detail: string; args: string; output: string | null; step: number; failed: boolean }
  | { kind: "thought"; at: string; text: string }
  | { kind: "said"; at: string; text: string }
  | { kind: "note"; at: string; text: string };
export type Outcome = { kind: "answer" | "text"; text: string } | { kind: "ask"; text: string; options: string[] };
export type Turn = {
  // Who opened the turn: the brief (first), a person, or news from the platform.
  from: { by: string; text: string; files: Sent[]; at: string; first: boolean; news: boolean } | null;
  steps: Step[];
  outcome: Outcome | null;
  start: string;
  end: string;
};

/** A tool's name as words: getAppLogs, get_app_logs and callMCPTool read as "Get app logs" and "Call MCP tool". */
export function humanize(name: string): string {
  const words = name
    .replace(/([A-Z]+)([A-Z][a-z])/g, "$1 $2")
    .replace(/([a-z0-9])([A-Z])/g, "$1 $2")
    .split(/[\s_-]+/)
    .filter(Boolean)
    .map((w) => (w.length > 1 && w === w.toUpperCase() ? w : w.toLowerCase()));
  const s = words.join(" ");
  return s.charAt(0).toUpperCase() + s.slice(1);
}

// The arguments that say what a call is about, in this order.
const about = ["name", "app", "server", "tool", "page", "change", "node", "task", "range"];

/** What a call is about, from its arguments: "nextcloud", "wiki · edit_page". */
export function detail(args: string): string {
  let v: unknown;
  try {
    v = JSON.parse(args);
  } catch {
    return "";
  }
  if (!v || typeof v !== "object") return "";
  const o = v as Record<string, unknown>;
  return about
    .flatMap((k) => (typeof o[k] === "string" && o[k] ? [o[k] as string] : []))
    .slice(0, 2)
    .join(" · ");
}

function field(args: string, key: string): unknown {
  try {
    const v = JSON.parse(args) as Record<string, unknown>;
    return v && typeof v === "object" ? v[key] : undefined;
  } catch {
    return undefined;
  }
}

const stepMark = /^\[step (\d+)\]\s*/;

export function turns(entries: Entry[]): Turn[] {
  const out: Turn[] = [];
  const calls = new Map<string, Extract<Step, { kind: "call" }>>();
  // The answer and question calls of the turn, until their outputs say they counted.
  const ends = new Map<string, { turn: Turn; kind: "answer" | "ask"; text: string; options: string[] }>();
  let cur: Turn | null = null;
  const open = (from: Turn["from"], at: string) => {
    cur = { from, steps: [], outcome: null, start: at, end: at };
    out.push(cur);
    return cur;
  };
  for (const { at, item: it } of entries) {
    const parts = it.parts ?? [];
    const text = parts.flatMap((p) => (p.attachment ? [] : [p.text])).join("\n").trim();
    const files = parts.flatMap((p) => (p.attachment ? [{ id: p.attachment, name: p.name ?? "file", mediaType: p.mediaType }] : []));
    // The brief, and a person's reply, open a turn; a later message
    // without an author is the platform's note to the model.
    if (it.type === "message" && it.role === "user" && (it.name || !cur)) {
      open({ by: it.name ?? "", text, files, at, first: !cur, news: it.name === "cell-operator" }, at);
      continue;
    }
    const t: Turn = cur ?? open(null, at);
    if (it.type === "message" && it.role === "user") {
      t.steps.push({ kind: "note", at, text });
    } else if (it.type === "message") {
      if (text) t.steps.push({ kind: "said", at, text });
    } else if (it.type === "reasoning") {
      if (it.text) t.steps.push({ kind: "thought", at, text: it.text });
    } else if (it.type === "function_call") {
      const name = it.name ?? "";
      const args = it.arguments ?? "";
      if (name === "answer" || name === "ask") {
        const q = field(args, name === "answer" ? "summary" : "question");
        const o = field(args, "options");
        ends.set(it.callId ?? "", {
          turn: t,
          kind: name,
          text: typeof q === "string" ? q.trim() : "",
          options: Array.isArray(o) ? o.filter((x): x is string => typeof x === "string" && !!x.trim()) : [],
        });
      } else {
        const c = { kind: "call" as const, at, name, label: humanize(name), detail: detail(args), args, output: null, step: 0, failed: false };
        calls.set(it.callId ?? "", c);
        t.steps.push(c);
      }
    } else {
      const output = it.output ?? "";
      const e = ends.get(it.callId ?? "");
      if (e) {
        if (!output.startsWith("ERROR") && e.text) settle(e);
      } else {
        const c = calls.get(it.callId ?? "");
        if (c) {
          const m = stepMark.exec(output);
          c.step = m ? Number(m[1]) : 0;
          c.output = m ? output.slice(m[0].length) : output;
          c.failed = output.startsWith("ERROR");
        }
      }
    }
    t.end = at;
  }
  // A turn that ended without an answer call ends with what the agent said last.
  for (const t of out) {
    const last = t.steps.at(-1);
    if (!t.outcome && last?.kind === "said") {
      t.steps.pop();
      t.outcome = { kind: "text", text: last.text };
    }
  }
  return out;
}

// Questions of one turn add up; their options count only for one question.
function settle(e: { turn: Turn; kind: "answer" | "ask"; text: string; options: string[] }) {
  const o = e.turn.outcome;
  if (e.kind === "answer") e.turn.outcome = { kind: "answer", text: e.text };
  else if (o?.kind === "ask") e.turn.outcome = { kind: "ask", text: `${o.text}\n\n${e.text}`, options: [] };
  else e.turn.outcome = { kind: "ask", text: e.text, options: e.options };
}

/** How long a turn took: "40 s", "2 min 5 s". */
export function lasted(t: Turn): string {
  const s = Math.max(0, Math.round((new Date(t.end).getTime() - new Date(t.start).getTime()) / 1000));
  return s < 60 ? `${s} s` : `${Math.floor(s / 60)} min ${s % 60} s`;
}
