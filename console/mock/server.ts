// `npm run mock`: the console without a cell. A Vite plugin answers the
// platform API (/v0/*) from the made-up cell in data.ts and signs the page in
// with a token that is no token, so design work needs no cluster. Reads are
// complete; of the writes only a decision on a change, starting or stopping
// a task, signing out assistants and sharing knowledge are played, in
// memory. Every other write says so.
import type { IncomingMessage, ServerResponse } from "node:http";
import { isIPv6 } from "node:net";
import type { Plugin } from "vite";
import { bytes, storedBody, trimSpace } from "../src/lib/text.ts";
import { cell, usage, type Cell } from "./data.ts";

// MOCK_ROLE=viewer or none (a person without a console role) signs in as such.
const people = { admin: { username: "anna", groups: ["cell-admins", "engineering"] }, viewer: { username: "paul", groups: ["cell-viewers"] }, none: { username: "lea", groups: ["finance"] } };
const role = (["viewer", "none"] as const).find((r) => r === process.env.MOCK_ROLE) ?? "admin";
const me = { ...people[role], role };

// The token the console's login would have stored. It expires never and was
// "obtained" long ago, so the client neither logs in nor treats it as new.
const signedIn = `sessionStorage.setItem("cell.tokens", JSON.stringify({ access: "mock", idToken: "", expires: 8.64e15, obtained: 0 }));`;

export class Refused extends Error {
  readonly status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

let state: Cell | undefined;
let assistants = 2; // signed in with the person's account (E-140)
const streams = new Set<ServerResponse>();
const tell = (e: object) => streams.forEach((s) => s.write(`data: ${JSON.stringify(e)}\n\n`));

function find<T extends { name: string }>(list: T[], name: string, what: string): T {
  const hit = list.find((x) => x.name === name);
  if (!hit) throw new Refused(404, `There is no ${what} ${name}.`);
  return hit;
}

// What a person reads of the shared knowledge (E-147); the mock knows no
// team's department.
const readable = (e: Cell["context"][number]) => e.owner === me.username || e.readers.some((r) => r === "*" || me.groups.includes(r.slice(6)));
const asRead = (e: Cell["context"][number]) => ({ ...e, mine: e.owner === me.username });
// Ids only grow, as the database's: past the highest ever given.
let lastEntry = 0;
const seen = (c: Cell) => (lastEntry = Math.max(lastEntry, ...c.context.map((x) => +x.id)));
const fields = ["title", "body", "ref", "app", "readers"];
const APP = /^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$/;
// Go's url.Parse (1.27), as far as the API's check of a ref needs it:
// whether an http or https URL parses with a host.
const hostByte = /[\w\-.~!$&'()*+,;=:[\]<>"]/;
function unescape(s: string, mode: "host" | "zone" | "other") {
  let out = "";
  for (let i = 0; i < s.length; ) {
    if (s[i] === "%") {
      const hex = s.slice(i + 1, i + 3);
      if (!/^[0-9a-f]{2}$/i.test(hex)) return null;
      const v = parseInt(hex, 16);
      if (mode === "host" && v < 0x80 && hex !== "25") return null;
      if (mode === "zone" && hex !== "25" && v !== 0x20 && !hostByte.test(String.fromCharCode(v))) return null;
      out += String.fromCharCode(v);
      i += 3;
    } else {
      if (mode !== "other" && s.charCodeAt(i) < 0x80 && !hostByte.test(s[i])) return null;
      out += s[i++];
    }
  }
  return out;
}
function goHost(host: string) {
  const open = host.lastIndexOf("[");
  if (open > 0) return false;
  if (open === 0) {
    const close = host.lastIndexOf("]");
    if (close < 0 || !/^(:\d*)?$/.test(host.slice(close + 1))) return false;
    const name = host.slice(1, close);
    const zone = name.indexOf("%25");
    const parts = zone < 0 ? [unescape(name, "host")] : [unescape(name.slice(0, zone), "host"), unescape(name.slice(zone), "zone")];
    if (parts.includes(null)) return false;
    // netip.ParseAddr: an IPv6 address and, after the first %, a zone that is not empty.
    const [addr, ...zoneName] = parts.join("").split("%");
    return isIPv6(addr) && (!zoneName.length || zoneName.join("%") !== "");
  }
  const colon = host.indexOf(":");
  return (colon < 0 || /^:\d*$/.test(host.slice(colon))) && unescape(host, "host") !== null;
}
export function goRef(ref: string) {
  const [raw, ...fragment] = ref.split("#");
  const scheme = /^([a-z][a-z0-9+\-.]*):/i.exec(raw);
  if (/[\x00-\x1f\x7f]/.test(raw) || unescape(fragment.join("#"), "other") === null || !scheme || !/^https?$/i.test(scheme[1])) return false;
  const rest = raw.slice(scheme[0].length).split("?")[0];
  if (!rest.startsWith("//")) return false;
  const [authority, path] = [rest.slice(2).split("/")[0], rest.slice(2).replace(/^[^/]*/, "")];
  const at = authority.lastIndexOf("@");
  const [user, host] = [authority.slice(0, Math.max(at, 0)), authority.slice(at + 1)];
  return host !== "" && goHost(host) && /^[\w\-.~!$&'()*+,;=%@:]*$/.test(user) && unescape(user, "other") !== null && unescape(path, "other") !== null;
}

// The fields a person writes, checked as the API checks them; the rest is
// the platform's. JSON null is no value, as in Go.
function written(x: Record<string, unknown>) {
  const s = (k: string) => (typeof x[k] === "string" ? x[k] : "");
  const [title, body, ref, app] = [trimSpace(s("title")), storedBody(s("body")), trimSpace(s("ref")), s("app")];
  const readers: unknown[] = [...new Set(Array.isArray(x.readers) ? x.readers : [])];
  const refused = (
    [
      [Object.keys(x).some((k) => !fields.includes(k)), `only ${fields.join(", ")} are written`],
      [fields.some((k) => x[k] != null && (k === "readers" ? !Array.isArray(x[k]) : typeof x[k] !== "string")), "readers is a list, the other fields text"],
      [!title || [...title].length > 200 || /[\x00-\x1f]/.test(title), "title: 1 to 200 characters on one line"],
      [bytes(body) > 20000, "body: at most 20000 bytes; link a longer document by ref"],
      [!!ref && (bytes(ref) > 2048 || !goRef(ref)), "ref: an http or https URL of at most 2048 bytes"],
      [!body && !ref, "an entry needs a body, a ref or both"],
      [!!app && !APP.test(app), `app ${app} is no app name`],
      [readers.length > 50 || readers.some((r) => typeof r !== "string" || !/^(\*|group:[^\x00-\x1f\x7f]{1,150})$/u.test(r)), "readers: * or group:<name>, at most 50"],
    ] as const
  ).find(([bad]) => bad);
  if (refused) throw new Refused(400, refused[1]);
  return { title, readers: (readers as string[]).sort(), ...(body ? { body } : {}), ...(ref ? { ref } : {}), ...(app ? { app } : {}) };
}

// What the API opens to an account without a console role.
const noRole = `${me.username} is in none of the groups cell-viewers, cell-auditors, cell-managers, cell-admins: ask an admin for access`;
const openToAll = ["GET whoami", "GET me/:name", "DELETE me/:name", "GET context", "POST context", "GET context/:name", "PUT context/:name", "DELETE context/:name"];

/** An RFC 3339 instant as Go reads a time.Time: its milliseconds since 1970 and a key that is equal for the same instant at any precision; undefined if it is none. */
function instant(t: unknown) {
  const m = typeof t === "string" ? /^(\d{4})-(\d\d)-(\d\d)T(\d\d):(\d\d):(\d\d)(?:\.(\d+))?(?:Z|([+-])(\d\d):(\d\d))$/.exec(t) : null;
  if (!m) return undefined;
  const [y, mo, d, h, mi, s, , , zh, zm] = m.slice(1).map(Number);
  const at = new Date(0);
  at.setUTCFullYear(y, mo - 1, d);
  at.setUTCHours(h, mi, s);
  // A field out of range (February 30, 24:00, second 60) rolls over in a Date; Go refuses it.
  if (at.getUTCFullYear() !== y || at.getUTCMonth() !== mo - 1 || at.getUTCDate() !== d || at.getUTCHours() !== h || at.getUTCMinutes() !== mi || at.getUTCSeconds() !== s || zh > 23 || zm > 59) return undefined;
  const offset = m[8] ? (m[8] === "-" ? -1 : 1) * (zh * 60 + zm) * 60000 : 0;
  const [whole, fraction] = [at.getTime() - offset, (m[7] ?? "").replace(/0+$/, "")];
  return { ms: whole + Number(fraction.slice(0, 3).padEnd(3, "0")), key: `${whole}.${fraction}` };
}

function limit(v: string) {
  if (!/^[+-]?\d+$/.test(v) || +v < 1 || +v > 20) throw new Refused(400, "limit: 1 to 20");
  return +v;
}

export function answer(c: Cell, method: string, path: string, query: URLSearchParams, body: Record<string, unknown>): unknown {
  const parts = path.split("/");
  // The API has no route with an empty or a fifth part: /v0/context/7/ is none.
  if (parts.length > 5 || parts.slice(1).includes("")) throw new Refused(404, `No route ${method} ${path}.`);
  const [, , a, b, d] = parts.map(decodeURIComponent); // /v0/<a>/<b>/<d>
  const now = new Date().toISOString();
  // models/usage is the one path whose second part is no name.
  const key = `${method} ${[a, b && (a === "models" ? b : ":name"), d].filter(Boolean).join("/")}`;
  if (role === "none" && !openToAll.includes(key)) throw new Refused(403, noRole);
  switch (key) {
    case "GET whoami":
      return me;
    case "GET me/:name":
      return { signedIn: assistants };
    case "DELETE me/:name": {
      const signedOut = assistants;
      assistants = 0;
      return { signedOut };
    }
    case "GET remote-agents":
      return c.remoteAgents;
    case "PUT remote-agents/:name": {
      const { url, description = "", agents = [], token } = body as { url?: unknown; description?: unknown; agents?: unknown; token?: unknown };
      if (typeof url !== "string" || !url.startsWith("https://") || typeof description !== "string" || !Array.isArray(agents) || (token !== undefined && typeof token !== "string"))
        throw new Refused(400, "url: the agent's A2A endpoint, https; description, agents and token as the API takes them");
      const i = c.remoteAgents.findIndex((r) => r.name === b);
      const old = c.remoteAgents[i];
      // No token keeps the saved one while the URL stays; an empty one drops it.
      const r = { name: b!, url, description, agents: agents.map(String), credential: token === undefined ? !!old?.credential && old.url === url : token !== "" };
      if (i < 0) c.remoteAgents.push(r);
      else c.remoteAgents[i] = r;
      return r;
    }
    case "DELETE remote-agents/:name":
      c.remoteAgents.splice(c.remoteAgents.indexOf(find(c.remoteAgents, b!, "remote agent")), 1);
      return undefined;
    case "GET apps":
      return c.apps;
    case "GET apps/:name":
      return find(c.apps, b!, "app");
    case "GET apps/:name/backups":
      return c.backups.filter((x) => x.app === b);
    case "GET apps/:name/events":
      return c.events[b!] ?? [];
    case "GET apps/:name/pods":
      return c.pods[b!] ?? [];
    case "GET apps/:name/logs":
      return Array.from({ length: 40 }, (_, i) => `${new Date(Date.now() - (40 - i) * 7000).toISOString()} ${i % 9 === 8 ? "WARN  slow request 812 ms GET /index.php/apps/files" : "INFO  request served 200"}`).join("\n");
    case "GET apps/:name/usage":
      return usage(Date.now(), query.get("range") ?? "24h", b === "nextcloud" ? 0.5 : 0.08, (b === "nextcloud" ? 470 : 180) * 1024 ** 2);
    case "GET nodes":
      return c.nodes;
    case "GET nodes/:name/usage": {
      const n = find(c.nodes, b!, "machine");
      return usage(Date.now(), query.get("range") ?? "24h", n.cpuUsed ?? 1, n.memoryUsed ?? 0);
    }
    case "GET changes":
      return c.changes.filter((x) => !query.get("app") || x.app === query.get("app"));
    case "GET tasks":
      return c.tasks;
    case "GET tasks/:name":
      return find(c.tasks, b!, "task");
    case "GET tasks/:name/items":
      return c.items[b!] ?? [];
    case "GET catalog":
      return c.catalog;
    case "GET notes":
      return c.notes;
    case "GET users":
      return c.users;
    case "GET groups":
      return c.groups;
    case "GET mail":
      return c.mail;
    case "GET models":
      return c.models;
    case "GET models/usage":
      return c.modelsUsage;
    case "GET backup-target":
      return c.backupTarget;
    case "GET security":
      return c.security;
    case "GET login-policy":
      return c.loginPolicy;
    case "GET actions":
      return { actions: c.actions };
    // ponytail: every word must start a word of the title or text; the
    // mock knows no phrases, or and ranking.
    case "GET context": {
      const [q, app] = [query.get("q") ?? "", query.get("app") ?? ""];
      if ([...q].length > 500) throw new Refused(400, "q: at most 500 characters of UTF-8");
      if (app && !APP.test(app)) throw new Refused(400, `app ${app} is no app name`);
      const most = limit(query.get("limit") || "10");
      const words = (s: string) => s.toLowerCase().split(/[^\p{L}\p{N}]+/u).filter(Boolean);
      const asked = words(q);
      return c.context
        .filter(readable)
        .filter((e) => !app || e.app === app)
        .filter((e) => asked.every((w) => words(`${e.title} ${e.body ?? ""}`).some((h) => h.startsWith(w))))
        .slice(0, most)
        .map(({ body, ...e }) => ({ ...asRead(e), ...(asked.length && body ? { snippet: body.split("\n")[0] } : {}) }));
    }
    case "GET context/:name": {
      const e = c.context.find((x) => x.id === b && readable(x));
      if (!e) throw new Refused(404, `There is no entry ${b} that ${me.username} may read.`);
      return asRead(e);
    }
    case "POST context": {
      seen(c);
      const e = { id: String(++lastEntry), owner: me.username, createdAt: now, updatedAt: now, ...written(body) };
      c.context.unshift(e);
      return asRead(e);
    }
    case "PUT context/:name":
    case "DELETE context/:name": {
      const i = c.context.findIndex((e) => e.id === b && e.owner === me.username);
      seen(c);
      if (i < 0) throw new Refused(404, `No entry ${b} of ${me.username}: only its owner changes an entry.`);
      if (method === "DELETE") return void c.context.splice(i, 1);
      const { updatedAt, ...change } = body;
      const fresh = written(change);
      // Go's zero time counts as none.
      const at = instant(updatedAt);
      if (!at || at.key === instant("0001-01-01T00:00:00Z")?.key) throw new Refused(400, "updatedAt: when the entry was last changed, as read");
      if (at.key !== instant(c.context[i].updatedAt)?.key) throw new Refused(409, `the entry changed since it was read: ${b}: read it again and change what it says now`);
      const { id, owner, createdAt } = c.context[i];
      // The version moves on, also when the clock repeats or goes back.
      const next = new Date(Math.max(Date.parse(now), at.ms + 1)).toISOString();
      return asRead((c.context[i] = { id, owner, createdAt, updatedAt: next, ...fresh }));
    }

    case "POST changes/:name/approve":
    case "POST changes/:name/reject": {
      const change = find(c.changes, b!, "change");
      if (change.phase !== "WaitingForApproval") throw new Refused(409, `${b} does not wait for a decision.`);
      const approved = d === "approve";
      change.approval = { ...change.approval, decision: approved ? "Approved" : "Rejected", by: me.username, at: now };
      change.phase = approved ? "Succeeded" : "Rejected";
      change.startedAt = approved ? now : null;
      change.finishedAt = now;
      tell({ type: "MODIFIED", kind: "ChangeRequest", name: change.name, app: change.app, phase: change.phase });
      return change;
    }
    case "POST tasks": {
      const kind = body.kind as Cell["tasks"][number]["kind"];
      const task: Cell["tasks"][number] = {
        name: `${kind}-mock-${c.tasks.length}`,
        kind,
        app: typeof body.app === "string" ? body.app : "",
        input: typeof body.input === "string" ? body.input : "",
        requester: { kind: "Human", name: me.username },
        phase: "Running",
        assignee: kind === "package" ? "packer" : "ops",
        createdAt: now,
        startedAt: now,
        finishedAt: null,
        result: "",
        answer: null,
        reply: null,
        stopped: null,
        steps: [{ at: now, call: "GET /v0/apps" }],
      };
      c.tasks.unshift(task);
      tell({ type: "ADDED", kind: "Task", name: task.name, phase: task.phase });
      return task;
    }
    case "POST tasks/:name/stop": {
      const task = find(c.tasks, b!, "task");
      task.phase = "Failed";
      task.finishedAt = now;
      task.stopped = { by: me.username, at: now };
      tell({ type: "MODIFIED", kind: "Task", name: task.name, phase: task.phase });
      return task;
    }
  }
  if (method === "GET") throw new Refused(404, `The mock has no answer for GET ${path}. Add it in console/mock/server.ts.`);
  throw new Refused(501, `The mock cell plays no ${method} ${path}. Use a real cell (make cell-up) for this.`);
}

export async function json(req: IncomingMessage): Promise<Record<string, unknown>> {
  req.setEncoding("utf8"); // a character split across chunks stays whole
  let raw = "";
  for await (const chunk of req) raw += chunk;
  // As Go's decoder: null is an empty object; anything else not an object is refused.
  let v: unknown = null;
  try {
    v = raw ? JSON.parse(raw) : null;
  } catch (e) {
    throw new Refused(400, `The body is no JSON: ${e instanceof Error ? e.message : String(e)}`);
  }
  if (v !== null && (typeof v !== "object" || Array.isArray(v))) throw new Refused(400, "The body is no JSON object.");
  return (v ?? {}) as Record<string, unknown>;
}

// The path as sent: URL parsing would resolve %2e segments the API refuses.
export const rawPath = (url = "/") => url.split(/[?#]/)[0];

export function mock(): Plugin {
  return {
    name: "mock-cell",
    transformIndexHtml: () => [{ tag: "script", children: signedIn, injectTo: "head-prepend" }],
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        const url = new URL(req.url ?? "/", "http://mock");
        const path = rawPath(req.url);
        if (!path.startsWith("/v0/")) return next();
        // The cell's domain is the one the console was opened on, as on a real cell.
        state ??= cell(Date.now(), (req.headers.host ?? "localhost").replace(/:\d+$/, "").replace(/^console\./, ""));
        const send = (status: number, body: unknown) => {
          const text = typeof body === "string";
          res.writeHead(status, { "Content-Type": text ? "text/plain; charset=utf-8" : "application/json" });
          res.end(text ? body : JSON.stringify(body));
        };
        if (path === "/v0/events") {
          if (role === "none") return send(403, { error: noRole });
          res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
          res.write(": connected\n\n");
          streams.add(res);
          const beat = setInterval(() => res.write(": keepalive\n\n"), 15_000);
          req.on("close", () => (clearInterval(beat), streams.delete(res)));
          return;
        }
        try {
          const method = req.method ?? "GET";
          const out = answer(state, method, path, url.searchParams, method === "GET" ? {} : await json(req));
          if (out === undefined) return void (res.writeHead(204), res.end());
          send(method === "POST" && /^\/v0\/(tasks|context)$/.test(path) ? 201 : 200, out);
        } catch (e) {
          if (!(e instanceof Refused)) server.config.logger.error(String(e));
          send(e instanceof Refused ? e.status : 500, { error: e instanceof Error ? e.message : String(e) });
        }
      });
    },
  };
}
