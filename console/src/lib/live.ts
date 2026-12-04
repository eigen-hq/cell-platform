// Live events of the cell (GET /v0/events) and of a task (GET
// /v0/tasks/{name}/stream), server-sent events. A stream needs the login's
// token, which EventSource cannot send, so it is read with fetch. It ends
// whenever a watch on the server ends: reconnect, with a growing pause
// while the API is away.
import type { components } from "./api/schema";

export type CellEvent = components["schemas"]["Event"];
export type RunEvent = components["schemas"]["RunEvent"];

/** What the model says in its turn as it comes (E-246); done once the turn ended. */
export type Said = { text: string; reasoning: string; done: boolean };
export const quiet: Said = { text: "", reasoning: "", done: false };

/**
 * Folds an event of a task's stream into what its model says now. A turn
 * that ended stays until the transcript holds it (settled) or the next one
 * starts. Steps show from the transcript, which records each at once.
 */
export function hear(s: Said, e: RunEvent): Said {
  switch (e.type) {
    case "RUN_STARTED":
    case "RUN_FINISHED":
    case "RUN_ERROR":
      return quiet;
    case "TEXT_MESSAGE_START":
      return { ...(s.done ? quiet : s), text: "" };
    case "REASONING_MESSAGE_START":
      return { ...(s.done ? quiet : s), reasoning: "" };
    case "TEXT_MESSAGE_CONTENT":
      return { ...s, text: s.text + (e.delta ?? "") };
    case "REASONING_MESSAGE_CONTENT":
      return { ...s, reasoning: s.reasoning + (e.delta ?? "") };
    case "TEXT_MESSAGE_END":
    case "REASONING_MESSAGE_END":
      return { ...s, done: true };
  }
  return s;
}

/** What still shows once the transcript was read again: an ended turn is in it. */
export const settled = (s: Said): Said => (s.done ? quiet : s);

/** Splits a stream buffer into the data of complete events and the rest. */
export function parseSSE(buffer: string): { data: string[]; rest: string } {
  const blocks = buffer.replace(/\r\n/g, "\n").split("\n\n");
  const rest = blocks.pop() ?? "";
  const data = blocks
    .map((b) =>
      b
        .split("\n")
        .filter((l) => l.startsWith("data:"))
        .map((l) => l.slice(5).replace(/^ /, ""))
        .join("\n"),
    )
    .filter((d) => d !== ""); // comments (": keepalive") carry no data
  return { data, rest };
}

/** The pause before the next try: doubles from one second up to thirty. */
export const backoff = (tries: number) => Math.min(1000 * 2 ** tries, 30_000);

/**
 * Follows the stream until stop() is called. open() answers the stream
 * (the API client's GET with parseAs "stream"); onState says whether the
 * stream is up, and why not. Task events come only with tasks: a running
 * task moves at each step, which a page without tasks need not hear.
 */
export function follow<E = CellEvent>(
  open: (signal: AbortSignal) => Promise<{ data?: ReadableStream<Uint8Array> | null; response: Response }>,
  onEvent: (e: E) => void,
  onState: (up: boolean, why?: string) => void,
  tasks = false,
): () => void {
  const ctrl = new AbortController();
  (async () => {
    for (let tries = 0; !ctrl.signal.aborted; tries++) {
      try {
        const r = await open(ctrl.signal);
        if (!r.response.ok || !r.data) throw new Error(`The event stream answered HTTP ${r.response.status}.`);
        onState(true);
        tries = 0;
        const reader = r.data.getReader();
        const text = new TextDecoder();
        let buffer = "";
        for (;;) {
          const { value, done } = await reader.read();
          if (done) break;
          const p = parseSSE(buffer + text.decode(value, { stream: true }));
          buffer = p.rest;
          for (const d of p.data) {
            const e = JSON.parse(d) as E;
            if (tasks || (e as { kind?: string }).kind !== "Task") onEvent(e);
          }
        }
        onState(false, "The stream ended; reconnecting.");
      } catch (e) {
        if (ctrl.signal.aborted) return;
        onState(false, e instanceof Error ? e.message : String(e));
      }
      await new Promise((r) => setTimeout(r, backoff(tries)));
    }
  })();
  return () => ctrl.abort();
}
