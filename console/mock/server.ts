// `npm run mock`: the console without a cell. A Vite plugin answers the
// platform API (/v0/*) from the made-up cell in data.ts and signs the page in
// with a token that is no token, so design work needs no cluster. Reads are
// complete; of the writes only a decision on a change, starting or stopping
// a task, the steps of a deploy, signing out assistants, sharing knowledge,
// the mailboxes, outside agents and tools, a new backup target and its
// retention and the files sent with a task or a reply are played, in memory.
// Every other write says so.
import type { IncomingMessage, ServerResponse } from "node:http";
import { isIPv6 } from "node:net";
import type { Plugin } from "vite";
import { bytes, storedBody, trimSpace } from "../src/lib/text.ts";
import { cell, disk, reach, usage, type Cell } from "./data.ts";
import type { components } from "../src/lib/api/schema";

type S = components["schemas"];

// MOCK_ROLE=viewer or none (a person without a console role) signs in as such.
const people = {
  admin: { username: "anna", groups: ["cell-admins", "engineering"] },
  viewer: { username: "paul", groups: ["cell-viewers"] },
  none: { username: "lea", groups: ["finance"] },
};
const role =
  (["viewer", "none"] as const).find((r) => r === process.env.MOCK_ROLE) ??
  "admin";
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
const tell = (e: object) =>
  streams.forEach((s) => s.write(`data: ${JSON.stringify(e)}\n\n`));

// A task as the API shows it: its steps only when read alone (E-245).
function taskView({ steps, ...t }: Cell["tasks"][number], alone = false) {
  return {
    ...t,
    stepCount: steps.length,
    lastStep: steps.at(-1) ?? null,
    ...(alone ? { steps } : {}),
  };
}

function find<T extends { name: string }>(
  list: T[],
  name: string,
  what: string,
): T {
  const hit = list.find((x) => x.name === name);
  if (!hit) throw new Refused(404, `There is no ${what} ${name}.`);
  return hit;
}

// What a person reads of the shared knowledge (E-147); the mock knows no
// team's department.
const readable = (e: Cell["context"][number]) =>
  e.owner === me.username ||
  e.readers.some(
    (r) =>
      r === "*" ||
      r === `user:id-${me.username}` ||
      (r.startsWith("group:") && me.groups.includes(r.slice(6))),
  );
// A person reader is user:<account id>, here id-<username>, named in names;
// one whose account is gone is left out (E-161).
function asRead(e: Cell["context"][number], c: Cell) {
  const names: Record<string, string> = {};
  for (const u of c.users) names[`user:id-${u.username}`] = u.username;
  const readers = e.readers.filter((r) => !r.startsWith("user:") || names[r]);
  const named = Object.fromEntries(
    readers.filter((r) => names[r]).map((r) => [r, names[r]]),
  );
  return {
    ...e,
    readers,
    ...(Object.keys(named).length ? { names: named } : {}),
    mine: e.owner === me.username && !e.externalId,
  };
}
// Ids only grow, as the database's: past the highest ever given.
let lastEntry = 0;
const seen = (c: Cell) =>
  (lastEntry = Math.max(lastEntry, ...c.context.map((x) => +x.id)));
const fields = ["title", "body", "ref", "app", "readers", "reviewBy"];
const APP = /^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$/;
// Go's url.Parse (1.27), as far as the API's check of a ref needs it:
// whether an http or https URL parses with a host.
const hostByte = /[\w\-.~!$&'()*+,;=:[\]<>"]/;
function unescape(s: string, mode: "host" | "zone" | "other") {
  let out = "";
  for (let i = 0; i < s.length;) {
    if (s[i] === "%") {
      const hex = s.slice(i + 1, i + 3);
      if (!/^[0-9a-f]{2}$/i.test(hex)) return null;
      const v = parseInt(hex, 16);
      if (mode === "host" && v < 0x80 && hex !== "25") return null;
      if (
        mode === "zone" &&
        hex !== "25" &&
        v !== 0x20 &&
        !hostByte.test(String.fromCharCode(v))
      )
        return null;
      out += String.fromCharCode(v);
      i += 3;
    } else {
      if (mode !== "other" && s.charCodeAt(i) < 0x80 && !hostByte.test(s[i]))
        return null;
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
    const parts =
      zone < 0
        ? [unescape(name, "host")]
        : [
            unescape(name.slice(0, zone), "host"),
            unescape(name.slice(zone), "zone"),
          ];
    if (parts.includes(null)) return false;
    // netip.ParseAddr: an IPv6 address and, after the first %, a zone that is not empty.
    const [addr, ...zoneName] = parts.join("").split("%");
    return isIPv6(addr) && (!zoneName.length || zoneName.join("%") !== "");
  }
  const colon = host.indexOf(":");
  return (
    (colon < 0 || /^:\d*$/.test(host.slice(colon))) &&
    unescape(host, "host") !== null
  );
}
export function goRef(ref: string) {
  const [raw, ...fragment] = ref.split("#");
  const scheme = /^([a-z][a-z0-9+\-.]*):/i.exec(raw);
  if (
    /[\x00-\x1f\x7f]/.test(raw) ||
    unescape(fragment.join("#"), "other") === null ||
    !scheme ||
    !/^https?$/i.test(scheme[1])
  )
    return false;
  const rest = raw.slice(scheme[0].length).split("?")[0];
  if (!rest.startsWith("//")) return false;
  const [authority, path] = [
    rest.slice(2).split("/")[0],
    rest.slice(2).replace(/^[^/]*/, ""),
  ];
  const at = authority.lastIndexOf("@");
  const [user, host] = [
    authority.slice(0, Math.max(at, 0)),
    authority.slice(at + 1),
  ];
  return (
    host !== "" &&
    goHost(host) &&
    /^[\w\-.~!$&'()*+,;=%@:]*$/.test(user) &&
    unescape(user, "other") !== null &&
    unescape(path, "other") !== null
  );
}

// The fields a person writes, checked as the API checks them; the rest is
// the platform's. JSON null is no value, as in Go.
function written(x: Record<string, unknown>, c: Cell, kept: string[] = []) {
  const s = (k: string) => (typeof x[k] === "string" ? x[k] : "");
  const [title, body, ref, app, reviewBy] = [
    trimSpace(s("title")),
    storedBody(s("body")),
    trimSpace(s("ref")),
    s("app"),
    s("reviewBy"),
  ];
  const readers: unknown[] = [
    ...new Set(Array.isArray(x.readers) ? x.readers : []),
  ];
  const refused = (
    [
      [
        Object.keys(x).some((k) => !fields.includes(k)),
        `only ${fields.join(", ")} are written`,
      ],
      [
        fields.some(
          (k) =>
            x[k] != null &&
            (k === "readers" ? !Array.isArray(x[k]) : typeof x[k] !== "string"),
        ),
        "readers is a list, the other fields text",
      ],
      [
        !title || [...title].length > 200 || /[\x00-\x1f]/.test(title),
        "title: 1 to 200 characters on one line",
      ],
      [
        bytes(body) > 20000,
        "body: at most 20000 bytes; link a longer document by ref",
      ],
      [
        !!ref && (bytes(ref) > 2048 || !goRef(ref)),
        "ref: an http or https URL of at most 2048 bytes",
      ],
      [!body && !ref, "an entry needs a body, a ref or both"],
      [!!app && !APP.test(app), `app ${app} is no app name`],
      [
        !!reviewBy && !/^\d{4}-\d{2}-\d{2}$/.test(reviewBy),
        "reviewBy: a day as 2006-01-02",
      ],
      [
        readers.length > 50 ||
          readers.some(
            (r) =>
              typeof r !== "string" ||
              !/^(\*|(group|user):[^\x00-\x1f\x7f]{1,150})$/u.test(r),
          ),
        "readers: *, group:<name> or user:<username>, at most 50",
      ],
    ] as const
  ).find(([bad]) => bad);
  if (refused) throw new Refused(400, refused[1]);
  // A person kept as read stays that account; one added is named by username.
  const accounts = (readers as string[]).map((r) => {
    if (!r.startsWith("user:") || kept.includes(r)) return r;
    if (!c.users.some((u) => u.username === r.slice(5)))
      throw new Refused(400, `reader ${r}: there is no person ${r.slice(5)}`);
    return `user:id-${r.slice(5)}`;
  });
  return {
    title,
    readers: [...new Set(accounts)].sort(),
    ...(body ? { body } : {}),
    ...(ref ? { ref } : {}),
    ...(app ? { app } : {}),
    ...(reviewBy ? { reviewBy } : {}),
  };
}

// What the API opens to an account without a console role.
const noRole = `${me.username} is in none of the groups cell-viewers, cell-auditors, cell-managers, cell-admins: ask an admin for access`;
const openToAll = [
  "GET whoami",
  "GET me/:name",
  "DELETE me/:name",
  "GET context",
  "POST context",
  "GET context/:name",
  "PUT context/:name",
  "DELETE context/:name",
];

/** An RFC 3339 instant as Go reads a time.Time: its milliseconds since 1970 and a key that is equal for the same instant at any precision; undefined if it is none. */
function instant(t: unknown) {
  const m =
    typeof t === "string"
      ? /^(\d{4})-(\d\d)-(\d\d)T(\d\d):(\d\d):(\d\d)(?:\.(\d+))?(?:Z|([+-])(\d\d):(\d\d))$/.exec(
          t,
        )
      : null;
  if (!m) return undefined;
  const [y, mo, d, h, mi, s, , , zh, zm] = m.slice(1).map(Number);
  const at = new Date(0);
  at.setUTCFullYear(y, mo - 1, d);
  at.setUTCHours(h, mi, s);
  // A field out of range (February 30, 24:00, second 60) rolls over in a Date; Go refuses it.
  if (
    at.getUTCFullYear() !== y ||
    at.getUTCMonth() !== mo - 1 ||
    at.getUTCDate() !== d ||
    at.getUTCHours() !== h ||
    at.getUTCMinutes() !== mi ||
    at.getUTCSeconds() !== s ||
    zh > 23 ||
    zm > 59
  )
    return undefined;
  const offset = m[8] ? (m[8] === "-" ? -1 : 1) * (zh * 60 + zm) * 60000 : 0;
  const [whole, fraction] = [
    at.getTime() - offset,
    (m[7] ?? "").replace(/0+$/, ""),
  ];
  return {
    ms: whole + Number(fraction.slice(0, 3).padEnd(3, "0")),
    key: `${whole}.${fraction}`,
  };
}

function limit(v: string) {
  if (!/^[+-]?\d+$/.test(v) || +v < 1 || +v > 20)
    throw new Refused(400, "limit: 1 to 20");
  return +v;
}

// The i-th line of a made-up log: requests, now and then a slow one;
// Vaultwarden fails at its config, the run before a crash ends in it.
const pages = [
  "/",
  "/login",
  "/api/v1/status",
  "/assets/app.js",
  "/index.php/apps/files",
];
function logLine(app: string, t: number, i: number, previous: boolean): string {
  const ts = new Date(t).toISOString();
  if (app === "vaultwarden")
    return i % 4 === 3
      ? `${ts} ERROR [vaultwarden::config] Error loading config: ADMIN_TOKEN is plain text. Since 1.36 it must be an Argon2 PHC string; hash it with 'vaultwarden hash' and set the result. at src/config.rs:1182 in vaultwarden::config::Config::load <- vaultwarden::main <- core::ops::function::FnOnce::call_once`
      : `${ts} INFO  [rocket::server] GET /alive answered 500 in ${2 + (i % 5)} ms`;
  if (previous)
    return i === 39
      ? `${ts} FATAL php-fpm child 2211 exited on signal 9 (SIGKILL) after 61.2 s`
      : `${ts} WARN  preview generator holds ${380 + i * 3} MiB`;
  return i % 9 === 8
    ? `${ts} WARN  slow request ${600 + ((i * 37) % 400)} ms GET ${pages[i % pages.length]}`
    : `${ts} INFO  request served 200 GET ${pages[i % pages.length]} in ${8 + ((i * 13) % 40)} ms`;
}

// A usage span ends at end, or now.
const end = (q: URLSearchParams) =>
  q.get("end") ? Date.parse(q.get("end")!) : Date.now();

// As the API (E-311): an admin's chart carries the actions on its target
// that started in the span, oldest first.
function marked(
  c: Cell,
  u: S["Usage"],
  target: string,
  q: URLSearchParams,
): S["Usage"] {
  if (role !== "admin") return u;
  const to = end(q);
  const from =
    to - ({ "1h": 36e5, "7d": 6048e5 }[q.get("range") ?? ""] ?? 864e5);
  const actions = c.actions
    .filter(
      (a) =>
        a.targets.includes(target) &&
        Date.parse(a.startedAt) >= from &&
        Date.parse(a.startedAt) < to,
    )
    .sort((a, b) => Date.parse(a.startedAt) - Date.parse(b.startedAt));
  return { ...u, actions };
}

// A made-up impact: an app ran lighter and faster after the action, a
// machine a little busier.
function impact(c: Cell, id: string): S["ActionImpact"] {
  const a = c.actions.find((x) => x.id === id);
  if (!a) throw new Refused(404, `no action ${id}`);
  const ended = a.endedAt ? Date.parse(a.endedAt) : undefined;
  const windows = [
    ["1h", 36e5],
    ["1d", 864e5],
    ["1w", 6048e5],
  ] as const;
  const targets = a.targets
    .filter((t) => /^(app|node)\//.test(t))
    .map((t) => {
      const app = t.startsWith("app/");
      return {
        target: t,
        windows: windows.map(([span, ms], i) => {
          const measured =
            ended === undefined
              ? 0
              : Math.round(Math.min(ms, Date.now() - ended) / 1000);
          const before = app
            ? {
                cpu: 0.42 - i * 0.03,
                memory: (480 - i * 12) * 1024 ** 2,
                available: 0.996 + i * 0.001,
                responseTime: 0.31 - i * 0.02,
                errors: 0.004,
              }
            : { cpu: 1.1, memory: 5.2 * 1024 ** 3 };
          const after =
            measured < 60
              ? {}
              : app
                ? {
                    cpu: 0.31,
                    memory: 395 * 1024 ** 2,
                    available: 1,
                    responseTime: 0.22,
                    errors: 0.0005,
                  }
                : { cpu: 1.4, memory: 5.9 * 1024 ** 3 };
          const others = c.actions
            .filter(
              (o) =>
                o.id !== a.id &&
                o.targets.includes(t) &&
                Math.abs(Date.parse(o.startedAt) - Date.parse(a.startedAt)) <
                  ms,
            )
            .sort((x, y) => Date.parse(x.startedAt) - Date.parse(y.startedAt));
          return { span, before, after, measured, others };
        }),
      };
    });
  return { action: a, targets };
}

// As the API (E-209): the files a message names, each kept and no other
// task's; they then belong to task.
function sent(c: Cell, ids: unknown, task: string): S["TaskAttachment"][] {
  if (ids === undefined || ids === null) return [];
  if (!Array.isArray(ids) || ids.length > 4)
    throw new Refused(400, "a message has at most 4 files");
  if (new Set(ids).size !== ids.length)
    throw new Refused(400, "a file is named twice");
  const files = ids.map((id) => {
    const f = typeof id === "string" ? c.files[id] : undefined;
    if (!f || (f.task && f.task !== task))
      throw new Refused(
        400,
        `no file ${String(id)} to send: send it again (one no task names stays a day)`,
      );
    return f;
  });
  return files.map(
    (f) => (
      (f.task = task),
      { id: f.id, name: f.name, mediaType: f.mediaType, size: f.size }
    ),
  );
}

// As the API's sniffing: an image, a PDF or UTF-8 text without NUL; "" for any other.
function fileType(d: Uint8Array): S["TaskAttachment"]["mediaType"] | "" {
  const head = String.fromCharCode(...d.subarray(0, 12));
  if (head.startsWith("\x89PNG\r\n\x1a\n")) return "image/png";
  if (head.startsWith("\xff\xd8\xff")) return "image/jpeg";
  if (head.startsWith("GIF87a") || head.startsWith("GIF89a"))
    return "image/gif";
  if (head.startsWith("RIFF") && head.slice(8) === "WEBP") return "image/webp";
  if (head.startsWith("%PDF-")) return "application/pdf";
  try {
    new TextDecoder("utf-8", { fatal: true }).decode(d);
  } catch {
    return "";
  }
  return d.includes(0) ? "" : "text/plain";
}

// settle shows saved providers pending until the gateway runs them, a few
// seconds (E-211, E-280).
function settle(c: Cell, v: S["Models"]): S["Models"] {
  const first = v.providers[0];
  const m: S["Models"] = {
    ...v,
    model:
      first &&
      (first.provider === "cell"
        ? first.model
        : `${first.name}/${first.model}`),
    configured: false,
    pending: v.providers.length > 0 || undefined,
  };
  c.models = m;
  setTimeout(
    () =>
      c.models === m &&
      (c.models = {
        ...m,
        configured: m.providers.length > 0,
        pending: undefined,
      }),
    3000,
  );
  return m;
}

export function answer(
  c: Cell,
  method: string,
  path: string,
  query: URLSearchParams,
  body: Record<string, unknown>,
): unknown {
  const parts = path.split("/");
  // The API has no route with an empty part or past /v0/<a>/<b>/<d>/<e>/<f>: /v0/context/7/ is none.
  if (parts.length > 7 || parts.slice(1).includes(""))
    throw new Refused(404, `No route ${method} ${path}.`);
  const [, , a, b, d, e, f] = parts.map(decodeURIComponent); // /v0/<a>/<b>/<d>/<e>/<f>
  const now = new Date().toISOString();
  // models/usage and mail/revoking are the paths whose second part is no name.
  // models/cell/<name> and models/keys/<name> are the models paths with a name in them.
  const key = `${method} ${[a, b && (a === "models" || a === "mail" ? b : ":name"), d && (a === "models" && (b === "cell" || b === "keys" || b === "providers") ? ":name" : d), e, f && ":id"].filter(Boolean).join("/")}`;
  if (role === "none" && !openToAll.includes(key))
    throw new Refused(403, noRole);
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
    case "GET agents":
      return c.agents;
    case "PATCH agents/:name": {
      const {
        paused,
        model,
        instructions,
        maxTasks,
        askFirst,
        withoutKinds,
        withoutTools,
      } = body as {
        paused?: unknown;
        model?: unknown;
        instructions?: unknown;
        maxTasks?: unknown;
        askFirst?: unknown;
        withoutKinds?: unknown;
        withoutTools?: unknown;
      };
      if (
        (paused ??
          model ??
          instructions ??
          maxTasks ??
          askFirst ??
          withoutKinds ??
          withoutTools) === undefined
      )
        throw new Refused(
          400,
          "send paused, model, instructions, maxTasks, askFirst, withoutKinds or withoutTools",
        );
      if (
        (withoutKinds !== undefined && !Array.isArray(withoutKinds)) ||
        (withoutTools !== undefined && !Array.isArray(withoutTools))
      )
        throw new Refused(400, "withoutKinds and withoutTools are lists");
      if (
        askFirst !== undefined &&
        (!Array.isArray(askFirst) ||
          askFirst.some((k) => k !== "update" && k !== "restart"))
      )
        throw new Refused(400, "askFirst holds update or restart");
      if (
        (paused !== undefined && typeof paused !== "boolean") ||
        (model !== undefined && typeof model !== "string") ||
        (instructions !== undefined && typeof instructions !== "string") ||
        (maxTasks !== undefined &&
          (!Number.isInteger(maxTasks) ||
            (maxTasks as number) < 1 ||
            (maxTasks as number) > 20))
      )
        throw new Refused(
          400,
          "paused true or false, model and instructions text, maxTasks 1 to 20",
        );
      const a = find(c.agents, b!, "agent");
      if (paused === true) a.paused = true;
      else if (paused === false) delete a.paused;
      if (model === "") delete a.model;
      else if (typeof model === "string") a.model = model;
      if (typeof instructions === "string") a.instructions = instructions;
      if (typeof maxTasks === "number") a.maxTasks = maxTasks;
      if (Array.isArray(askFirst))
        a.askFirst = [...new Set(askFirst as string[])];
      if (Array.isArray(withoutKinds))
        a.withoutKinds = [...new Set(withoutKinds as string[])];
      if (Array.isArray(withoutTools))
        a.withoutTools = [...new Set(withoutTools as string[])];
      return a;
    }
    case "GET remote-agents":
      return c.remoteAgents;
    case "PUT remote-agents/:name": {
      const {
        url,
        description = "",
        agents = [],
        token,
      } = body as {
        url?: unknown;
        description?: unknown;
        agents?: unknown;
        token?: unknown;
      };
      if (
        typeof url !== "string" ||
        !url.startsWith("https://") ||
        typeof description !== "string" ||
        !Array.isArray(agents) ||
        (token !== undefined && typeof token !== "string")
      )
        throw new Refused(
          400,
          "url: the agent's A2A endpoint, https; description, agents and token as the API takes them",
        );
      const i = c.remoteAgents.findIndex((r) => r.name === b);
      const old = c.remoteAgents[i];
      // No token keeps the saved one while the URL stays; an empty one drops it.
      const r = {
        name: b!,
        url,
        description,
        agents: agents.map(String),
        credential:
          token === undefined
            ? !!old?.credential && old.url === url
            : token !== "",
      };
      if (i < 0) c.remoteAgents.push(r);
      else c.remoteAgents[i] = r;
      return r;
    }
    case "DELETE remote-agents/:name":
      c.remoteAgents.splice(
        c.remoteAgents.indexOf(find(c.remoteAgents, b!, "remote agent")),
        1,
      );
      return undefined;
    case "GET mcp-servers":
      return c.mcpServers;
    case "PUT mcp-servers/:name": {
      const {
        url,
        description = "",
        agents = [],
        readOnly = [],
        token,
        version = "",
      } = body as {
        url?: unknown;
        description?: unknown;
        agents?: unknown;
        readOnly?: unknown;
        token?: unknown;
        version?: unknown;
      };
      if (
        typeof url !== "string" ||
        !url.startsWith("https://") ||
        typeof description !== "string" ||
        !Array.isArray(agents) ||
        !Array.isArray(readOnly) ||
        (token !== undefined && typeof token !== "string")
      )
        throw new Refused(
          400,
          "url: the server's MCP endpoint, https; description, agents, readOnly and token as the API takes them",
        );
      const i = c.mcpServers.findIndex((r) => r.name === b);
      const old = c.mcpServers[i];
      if (version !== (old?.version ?? ""))
        throw new Refused(
          409,
          `MCP server ${b} changed meanwhile: read it again and change what it says now`,
        );
      const r = {
        name: b!,
        url,
        description,
        agents: agents.map(String),
        readOnly: readOnly.map(String),
        credential:
          token === undefined
            ? !!old?.credential && old.url === url
            : token !== "",
        version: String(Number(old?.version ?? 0) + 1),
      };
      if (i < 0) c.mcpServers.push(r);
      else c.mcpServers[i] = r;
      return r;
    }
    case "DELETE mcp-servers/:name":
      c.mcpServers.splice(
        c.mcpServers.indexOf(find(c.mcpServers, b!, "MCP server")),
        1,
      );
      return undefined;
    case "GET mcp-servers/:name/tools":
      find(c.mcpServers, b!, "MCP server");
      return { tools: c.mcpTools[b!] ?? [] };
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
      return Array.from({ length: 40 }, (_, i) =>
        logLine(
          b!,
          Date.now() - (40 - i) * 7000,
          i,
          query.get("previous") === "true",
        ),
      ).join("\n");
    case "GET apps/:name/usage":
      return marked(
        c,
        {
          ...reach(
            usage(
              end(query),
              query.get("range") ?? "24h",
              b === "nextcloud" ? 0.5 : 0.08,
              (b === "nextcloud" ? 470 : 180) * 1024 ** 2,
            ),
          ),
          ...(b === "nextcloud"
            ? {
                memoryRequest: 512 * 1024 ** 2,
                memoryLimit: 1024 ** 3,
                cpuRequest: 0.5,
                cpuLimit: 2,
              }
            : { memoryRequest: 128 * 1024 ** 2 }),
        },
        `app/${b}`,
        query,
      );
    case "GET nodes":
      return c.nodes;
    case "GET health":
      return c.health;
    case "PATCH nodes/:name": {
      const n = find(c.nodes, b!, "machine");
      if (typeof body.site === "string") n.site = body.site.trim() || undefined;
      if (typeof body.trusted === "boolean") n.trusted = body.trusted;
      return n;
    }
    case "PATCH apps/:name": {
      const a = find(c.apps, b!, "app");
      const ch = {
        ...c.changes[0],
        name: `${a.name}-update-mock-${c.changes.length}`,
        app: a.name,
        action: "update" as const,
        requester: { kind: "Human" as const, name: me.username },
        reason: String(body.reason ?? ""),
        risk: "high",
        patch: (body.patch ?? null) as never,
        approval: { required: true, at: null },
        phase: "WaitingForApproval" as const,
        createdAt: new Date().toISOString(),
        startedAt: null,
        finishedAt: null,
        task: undefined,
        mayDecide: true,
      };
      c.changes.unshift(ch);
      tell({
        type: "ADDED",
        kind: "ChangeRequest",
        name: ch.name,
        app: ch.app,
        phase: ch.phase,
      });
      return ch;
    }
    case "POST nodes/:name/gone": {
      const n = find(c.nodes, b!, "machine");
      if (n.role === "server" || n.ready)
        throw new Refused(
          409,
          `${b} is not a machine that can be declared gone`,
        );
      n.gone = true;
      return n;
    }
    case "GET nodes/:name/usage": {
      const n = find(c.nodes, b!, "machine");
      return marked(
        c,
        disk(
          usage(
            end(query),
            query.get("range") ?? "24h",
            n.cpuUsed ?? 1,
            n.memoryUsed ?? 0,
          ),
          n.diskUsed ?? 0,
          n.disk,
          n.diskGrowth ?? 0,
        ),
        `node/${b}`,
        query,
      );
    }
    case "GET trends": {
      const range = query.get("range") ?? "7d";
      const span = (range === "24h" ? 1 : 7) * 86_400_000;
      const on = (target: string) =>
        me.role === "admin"
          ? c.actions.filter(
              (a) =>
                a.targets.includes(target) &&
                Date.now() - Date.parse(a.startedAt) < span,
            )
          : undefined;
      const shift = (
        target: string,
        figure: string,
        before: number,
        now: number,
        worse: boolean,
      ) => ({
        target,
        figure,
        before,
        now,
        worse,
        ...(on(target)?.length ? { actions: on(target) } : {}),
      });
      return {
        range,
        from: new Date(Date.now() - span).toISOString(),
        to: new Date().toISOString(),
        shifts:
          range === "24h"
            ? [shift("app/vaultwarden", "available", 1, 0.62, true)]
            : [
                shift("app/vaultwarden", "available", 1, 0.91, true),
                shift("app/nextcloud", "responseTime", 0.31, 0.74, true),
                shift(
                  "app/nextcloud",
                  "memory",
                  520 * 2 ** 20,
                  690 * 2 ** 20,
                  true,
                ),
                shift("app/forgejo", "errors", 0, 0.004, true),
                shift("node/m2", "cpu", 1.8, 0.9, false),
              ],
      };
    }
    case "GET changes":
      return c.changes.filter(
        (x) => !query.get("app") || x.app === query.get("app"),
      );
    case "GET changes/:name":
      return find(c.changes, b!, "change");
    case "GET tasks":
      return c.tasks.map((t) => taskView(t));
    case "GET tasks/:name":
      return taskView(find(c.tasks, b!, "task"), true);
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
    case "GET mail/revoking":
      return { revoking: [] };
    case "GET mail/backup":
      return c.mailBackup;
    case "POST mail/restore": {
      const copy = String(body.copy ?? "");
      if (!c.mailBackup.copies.some((k) => k.name === copy))
        throw new Refused(
          404,
          `the backup target holds no copy ${copy}; GET /v0/mail/backup lists those it holds`,
        );
      const change: Cell["changes"][number] = {
        name: `cell-mail-restore-${Math.random().toString(36).slice(2, 7)}`,
        app: "cell-mail",
        action: "restore",
        backup: copy,
        requester: { kind: "Human", name: me.username },
        reason: String(body.reason || "bring the mailboxes back"),
        risk: "high",
        patch: null,
        approval: { required: true, at: null },
        phase: "WaitingForApproval",
        createdAt: now,
        startedAt: null,
        finishedAt: null,
        checks: [],
        mayDecide: true,
        checkedFrom: null,
        rollback: { kind: "none" },
      };
      c.changes.unshift(change);
      tell({
        type: "ADDED",
        kind: "ChangeRequest",
        name: change.name,
        app: change.app,
        phase: change.phase,
      });
      return change;
    }
    case "GET models":
      return c.models;
    case "PUT models": {
      // The mock checks no key. Providers are pending until the gateway runs
      // them (E-211, E-280): a few seconds.
      const {
        provider = "anthropic",
        baseUrl,
        model,
      } = body as S["ModelsRequest"];
      const cell = provider === "cell";
      const name =
        (body as S["ModelsRequest"]).name || (cell ? "open" : provider);
      const p = {
        name,
        provider,
        baseUrl: cell ? undefined : baseUrl,
        model:
          model ?? (cell ? "cell-qwen3-4b-instruct-2507" : "claude-opus-5-5"),
      };
      const providers = c.models.providers.some((x) => x.name === name)
        ? c.models.providers.map((x) => (x.name === name ? p : x))
        : [...c.models.providers, p];
      return settle(c, { ...c.models, providers });
    }
    case "PUT models/routing": {
      const { order, tokensPerHour, longContext } =
        body as S["ModelRoutingRequest"];
      const providers = order
        ? order.map((n) => c.models.providers.find((x) => x.name === n)!)
        : c.models.providers;
      return settle(c, { ...c.models, providers, tokensPerHour, longContext });
    }
    case "DELETE models/providers/:name":
      return settle(c, {
        ...c.models,
        providers: c.models.providers.filter((x) => x.name !== d),
      });
    case "GET models/cell":
      return c.cellModels;
    case "GET models/room": {
      const units: Record<string, number> = {
        Ki: 2 ** 10,
        Mi: 2 ** 20,
        Gi: 2 ** 30,
        Ti: 2 ** 40,
        K: 1e3,
        M: 1e6,
        G: 1e9,
      };
      const q = query.get("memory");
      const m = q && /^(\d+(?:\.\d+)?)([KMGT]i?)?$/.exec(q);
      if (q && !m)
        throw new Refused(400, "memory: the memory a copy needs, such as 8Gi");
      const need = m ? Number(m[1]) * (units[m[2] ?? ""] ?? 1) : 0;
      const own = query.get("model") ?? "";
      let all = 0;
      const machines = c.machineRoom.map((r) => {
        const free = Math.max(r.memory - r.requested + (r.models[own] ?? 0), 0);
        const copies = need
          ? r.open
            ? Math.floor(free / need)
            : 0
          : undefined;
        all += copies ?? 0;
        return {
          name: r.name,
          memory: r.memory,
          requested: r.requested,
          free,
          open: r.open,
          copies,
        };
      });
      return { machines, copies: need ? all : undefined };
    }
    case "PUT models/cell/:name": {
      const {
        file,
        memory,
        replicas = 1,
        storage,
      } = body as {
        file: string;
        memory: string;
        replicas?: number;
        storage?: string;
      };
      const was = c.cellModels.find((m) => m.name === d);
      const m: S["CellModel"] = {
        name: d,
        model: `cell-${d}`,
        file,
        memory,
        replicas,
        storage: was?.storage ?? storage ?? "8Gi",
        ready: was ? Math.min(was.ready, replicas) : 0,
        apps: was?.apps ?? [],
        agents: was?.agents ?? [],
      };
      c.cellModels = [...c.cellModels.filter((x) => x.name !== d), m].sort(
        (x, y) => x.name.localeCompare(y.name),
      );
      if (!was)
        setTimeout(
          () => c.cellModels.find((x) => x === m) && (m.ready = m.replicas),
          3000,
        );
      return m;
    }
    case "DELETE models/cell/:name": {
      if (!c.cellModels.some((m) => m.name === d))
        throw new Refused(404, `No model ${d}.`);
      c.cellModels = c.cellModels.filter((m) => m.name !== d);
      return undefined;
    }
    case "GET sso-clients":
      return c.ssoClients;
    case "POST sso-clients":
    case "PUT sso-clients/:name": {
      const r = body as S["SSOClientRequest"];
      const name = b ?? r.name ?? "";
      if (!/^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$/.test(name))
        throw new Refused(
          400,
          `name "${name}": lowercase letters, digits and dashes, starting with a letter, at most 40`,
        );
      if (!r.everyone === !(r.groups ?? []).length)
        throw new Refused(400, "name the groups who may sign in, or everyone");
      if (
        r.redirectUris.some((u) => !u.startsWith("https://") || u.includes("*"))
      )
        throw new Refused(400, "redirect addresses: https without wildcards");
      const was = c.ssoClients.find((x) => x.name === name);
      if (!b && was)
        throw new Refused(409, `single sign-on "${name}": the name is taken`);
      if (b && !was)
        throw new Refused(404, `single sign-on "${name}": not found`);
      const v: S["SSOClient"] = {
        name,
        title: r.title || name,
        clientId: `cell-sso-${name}`,
        issuer: `https://auth.${c.mailboxes.domain}/realms/cell`,
        redirectUris: r.redirectUris,
        groups: r.everyone ? [] : (r.groups ?? []),
        everyone: !!r.everyone,
      };
      c.ssoClients = [...c.ssoClients.filter((x) => x.name !== name), v].sort(
        (x, y) => x.name.localeCompare(y.name),
      );
      return b ? v : { ...v, secret: crypto.randomUUID().replaceAll("-", "") };
    }
    case "DELETE sso-clients/:name": {
      if (!c.ssoClients.some((x) => x.name === b))
        throw new Refused(404, `single sign-on "${b}": not found`);
      c.ssoClients = c.ssoClients.filter((x) => x.name !== b);
      return undefined;
    }
    case "GET channels":
      return c.channels;
    case "PUT channels/:name": {
      const url = String((body as { url?: unknown }).url ?? "").trim();
      if (!/^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$/.test(b))
        throw new Refused(
          400,
          "name: a lowercase name of at most 40 characters",
        );
      if (!url || url.startsWith("http://"))
        throw new Refused(
          400,
          "url: an https webhook URL or a service URL such as telegram://TOKEN@telegram?chats=@channel",
        );
      if (url.includes("fail"))
        throw new Refused(
          400,
          `test message to ${b} failed: sending message: got unexpected HTTP status: 404 Not Found`,
        );
      const host = url.startsWith("https://") ? new URL(url).host : "";
      const service =
        host === "hooks.slack.com"
          ? "slack"
          : host.endsWith("discord.com")
            ? "discord"
            : host === "chat.googleapis.com"
              ? "googlechat"
              : host.endsWith(".powerplatform.com")
                ? "teams"
                : host === "ntfy.sh"
                  ? "ntfy"
                  : host
                    ? "generic"
                    : url.split(":")[0].split("+")[0];
      const ch = { name: b, service };
      c.channels = [...c.channels.filter((x) => x.name !== b), ch].sort(
        (x, y) => x.name.localeCompare(y.name),
      );
      return ch;
    }
    case "DELETE channels/:name":
      c.channels = c.channels.filter((x) => x.name !== b);
      return undefined;
    case "POST channels/:name/test":
      if (!c.channels.some((x) => x.name === b))
        throw new Refused(404, `no channel ${b}`);
      return undefined;
    case "GET models/keys":
      return c.modelKeys;
    case "POST models/keys": {
      const { name } = body as { name: string };
      if (!/^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$/.test(name))
        throw new Refused(
          400,
          `name "${name}": lowercase letters, digits and dashes, starting with a letter, at most 40`,
        );
      if (c.modelKeys.some((k) => k.name === name))
        throw new Refused(
          409,
          `a key "${name}" exists: remove it first to make a new one`,
        );
      const k = { name, created: now, by: me.username, stopped: false };
      c.modelKeys = [...c.modelKeys, k].sort((x, y) =>
        x.name.localeCompare(y.name),
      );
      const host = `https://models.${c.mailboxes.domain}`;
      return {
        ...k,
        key: `cell-${crypto.randomUUID().replaceAll("-", "").toUpperCase()}`,
        anthropicUrl: host,
        openaiUrl: `${host}/v1`,
      };
    }
    case "DELETE models/keys/:name": {
      if (!c.modelKeys.some((k) => k.name === d))
        throw new Refused(404, `no key "${d}"`);
      c.modelKeys = c.modelKeys.filter((k) => k.name !== d);
      delete c.modelsBudget.keys[d];
      return undefined;
    }
    case "GET models/usage":
      return c.modelsUsage;
    case "GET models/prices":
      return c.modelPrices;
    case "GET models/budget":
      return c.modelsBudget;
    case "PUT models/budget": {
      // The mock checks nothing; the spend stays.
      const {
        currency,
        monthly = 0,
        agents = {},
        keys = {},
        apps = {},
        departments = {},
        prices = {},
      } = body as S["ModelsBudget"];
      c.modelsBudget = {
        currency,
        monthly,
        agents,
        keys,
        apps,
        departments,
        prices,
        spent: c.modelsBudget.spent,
      };
      return c.modelsBudget;
    }
    case "GET backup-gaps":
      return c.backupGaps;
    case "GET backup-target":
      return c.backupTarget;
    case "GET backup-settings":
      return c.backupSettings;
    case "PUT backup-settings": {
      const { retentionDays, keepCopies } = body as S["BackupSettings"];
      if (
        !Number.isInteger(retentionDays) ||
        retentionDays < 7 ||
        retentionDays > 365
      )
        throw new Refused(400, "retentionDays must be 7 to 365");
      if (!Number.isInteger(keepCopies) || keepCopies < 1 || keepCopies > 100)
        throw new Refused(400, "keepCopies: from 1 to 100");
      c.backupSettings = { retentionDays, keepCopies };
      return c.backupSettings;
    }
    case "GET security":
      return c.security;
    case "GET login-policy":
      return c.loginPolicy;
    case "GET actions":
      return { actions: c.actions };
    case "GET actions/:name/impact":
      return impact(c, b!);
    case "GET deploys":
      return c.deploys;
    case "GET deploys/:name":
      return find(c.deploys, b!, "deploy");
    case "GET deploys/:name/files": {
      const deploy = find(c.deploys, b!, "deploy");
      const path = query.get("path") ?? "";
      if (path.endsWith(".env"))
        return {
          path,
          text: "MAIL_PASSWORD=\nTRACKER_TOKEN=\n",
          withheld: "An env file is sent with its names only.",
        };
      return {
        path,
        text:
          deploy.input.text ??
          `# ${path} of ${deploy.name}\nFROM node:24-alpine\nWORKDIR /app\nCOPY . .\nRUN npm ci\nEXPOSE 3000\nCMD ["node", "server.js"]\n`,
      };
    }

    // A deploy's steps, played at once: read, started, credentials entered.
    case "POST deploys":
    case "POST deploys/:name": {
      if (b && b !== "upload")
        throw new Refused(404, `The mock has no POST ${path}.`);
      const kind = (
        b ? "upload" : body.kind
      ) as Cell["deploys"][number]["input"]["kind"];
      const text = (k: string) =>
        typeof body[k] === "string" ? (body[k] as string) : undefined;
      const input = b
        ? { kind, file: query.get("file") ?? "upload.zip" }
        : {
            kind,
            url: text("url"),
            ref: text("ref"),
            path: text("path"),
            text: text("text"),
            catalog: text("catalog"),
            app: text("app"),
          };
      const given =
        kind === "image"
          ? String(input.url).split(/[:@]/)[0]
          : String(
              input.file ?? input.url ?? input.catalog ?? input.app ?? kind,
            );
      const name =
        given
          .split(/[/:@.]/)
          .filter(Boolean)
          .at(kind === "upload" ? 0 : -1) ?? kind;
      const proposed =
        name
          .toLowerCase()
          .replace(/[^a-z0-9-]+/g, "-")
          .replace(/^-+|-+$/g, "")
          .slice(0, 40) || "app";
      const deploy: Cell["deploys"][number] = {
        name: `${proposed}-${Math.random().toString(36).slice(2, 6)}`,
        input,
        requester: { kind: "Human", name: me.username },
        cancelled: false,
        revision: 0,
        stage: "Understood",
        summary:
          "The mock read it as an app with a Dockerfile that listens on port 8080.",
        proposedName: proposed,
        detected: { kind: "dockerfile", path: "Dockerfile", port: 8080 },
        manifest: null,
        history: [
          { stage: "Reading", at: now },
          { stage: "Understood", at: now },
        ],
        createdAt: now,
        credentials: [],
        ...(query.get("again")
          ? {
              start: {
                ...find(c.deploys, query.get("again")!, "deploy").start!,
                at: now,
                follows: query.get("again")!,
              },
              stage: "Build" as const,
            }
          : {}),
      };
      c.deploys.unshift(deploy);
      return deploy;
    }
    case "POST deploys/:name/start":
    case "POST deploys/:name/adjust": {
      const old = find(c.deploys, b!, "deploy");
      if (d === "start" && (old.stage !== "Understood" || old.start))
        throw new Refused(409, `${b} is not waiting for its start.`);
      if (d === "adjust" && old.stage !== "WaitingForApproval")
        throw new Refused(409, `${b} is past its install.`);
      const mode = body.mode === "personal" ? "personal" : "company";
      const appName = String(body.name);
      if (c.apps.some((a) => a.name === appName))
        throw new Refused(409, `app "${appName}" is already installed`);
      const setup = body.setup as S["DeploySetup"] | undefined;
      const deploy =
        d === "start"
          ? old
          : {
              ...old,
              name: `${appName}-${Math.random().toString(36).slice(2, 6)}`,
              createdAt: now,
              history: [{ stage: "Reading", at: now }],
            };
      if (d === "adjust") {
        old.cancelled = true;
        old.stage = "Cancelled";
        old.history.push({ stage: "Cancelled", at: now, note: "adjusted" });
        c.deploys.unshift(deploy);
      }
      deploy.start = {
        by: me.username,
        at: now,
        name: appName,
        mode,
        ...(mode === "personal" ? { owner: me.username } : {}),
        ...(setup ? { setup } : {}),
      };
      // The mock prepares at once: what the platform found, the person's
      // setup on top, and the install waiting for their one look (E-355).
      deploy.found = {
        login: setup?.login ?? "proxy",
        database: setup?.database ?? { use: true, engine: "postgres" },
        storage: setup?.storage ?? [{ path: "/data", size: "5Gi" }],
      };
      if (mode === "company") {
        const change = {
          ...c.changes[0],
          name: `${deploy.name}-r0`,
          app: appName,
          action: "install",
          phase: "WaitingForApproval",
          revision: "",
          reason: `Deploy ${deploy.name}`,
          requester: { kind: "Human" as const, name: me.username },
          approval: { required: true },
          task: undefined,
          createdAt: now,
          startedAt: null,
          finishedAt: null,
        } as S["ChangeRequest"];
        c.changes.unshift(change);
        deploy.change = change.name;
        deploy.stage = "WaitingForApproval";
        deploy.summary = `App ${appName} is ready to install: look at what it gets, then install it.`;
      } else deploy.stage = "Build";
      deploy.history.push({ stage: deploy.stage, at: now });
      return deploy;
    }
    case "POST deploys/:name/cancel": {
      const deploy = find(c.deploys, b!, "deploy");
      if (deploy.stage === "Ready" || deploy.stage === "Failed")
        throw new Refused(409, `${b} has ended.`);
      deploy.cancelled = true;
      deploy.stage = "Cancelled";
      deploy.history.push({
        stage: "Cancelled",
        at: now,
        note: `cancelled by ${me.username}`,
      });
      return deploy;
    }
    case "POST deploys/:name/again": {
      const old = find(c.deploys, b!, "deploy");
      if (c.deploys.some((x) => x.start?.follows === old.name))
        throw new Refused(409, `${b} ran again already.`);
      const deploy = {
        ...old,
        name: `${old.start?.name ?? old.name}-${Math.random().toString(36).slice(2, 6)}`,
        stage: "Reading" as const,
        summary: "",
        question: undefined,
        detected: undefined,
        app: undefined,
        appUID: undefined,
        cancelled: false,
        createdAt: now,
        history: [{ stage: "Reading", at: now }],
        ...(old.start
          ? {
              start: {
                ...old.start,
                at: now,
                follows: old.name,
                ...(old.appUID ? { appUID: old.appUID } : {}),
              },
            }
          : {}),
      };
      if (typeof body.text === "string" && body.text)
        deploy.input = { ...old.input, text: body.text };
      c.deploys.unshift(deploy);
      return deploy;
    }
    case "PUT deploys/:name/credentials": {
      const deploy = find(c.deploys, b!, "deploy");
      if (!deploy.start || deploy.cancelled)
        throw new Refused(409, `${b} is not started or cancelled.`);
      const values = (body.values ?? {}) as Record<string, string>;
      for (const k of Object.keys(values)) {
        const cred = deploy.credentials.find((x) => x.name === k);
        if (!cred)
          throw new Refused(400, `${k} is none of the deploy's credentials.`);
        cred.set = true; // the mock keeps no value, as the platform returns none
      }
      if (
        deploy.stage === "WaitingForYou" &&
        deploy.credentials.every((x) => x.set)
      ) {
        deploy.stage = "Start";
        delete deploy.question;
        deploy.history.push({
          stage: "Start",
          at: now,
          note: "Credentials entered.",
        });
      }
      return undefined;
    }
    // ponytail: every word must start a word of the title or text; the
    // mock knows no phrases, or and ranking.
    case "GET context": {
      const [q, app] = [query.get("q") ?? "", query.get("app") ?? ""];
      if ([...q].length > 500)
        throw new Refused(400, "q: at most 500 characters of UTF-8");
      if (app && !APP.test(app))
        throw new Refused(400, `app ${app} is no app name`);
      const most = limit(query.get("limit") || "10");
      const words = (s: string) =>
        s
          .toLowerCase()
          .split(/[^\p{L}\p{N}]+/u)
          .filter(Boolean);
      const asked = words(q);
      return c.context
        .filter(readable)
        .filter((e) => !app || e.app === app)
        .filter((e) =>
          asked.every((w) =>
            words(`${e.title} ${e.body ?? ""}`).some((h) => h.startsWith(w)),
          ),
        )
        .slice(0, most)
        .map(({ body, ...e }) => ({
          ...asRead(e, c),
          ...(asked.length && body ? { snippet: body.split("\n")[0] } : {}),
        }));
    }
    case "GET context/:name": {
      const e = c.context.find((x) => x.id === b && readable(x));
      if (!e)
        throw new Refused(
          404,
          `There is no entry ${b} that ${me.username} may read.`,
        );
      return asRead(e, c);
    }
    case "POST context": {
      seen(c);
      const e = {
        id: String(++lastEntry),
        owner: me.username,
        createdAt: now,
        updatedAt: now,
        ...written(body, c),
      };
      c.context.unshift(e);
      return asRead(e, c);
    }
    case "PUT context/:name":
    case "DELETE context/:name": {
      const i = c.context.findIndex(
        (e) => e.id === b && e.owner === me.username && !e.externalId,
      );
      seen(c);
      if (i < 0)
        throw new Refused(
          404,
          `No entry ${b} of ${me.username}: only its owner changes an entry.`,
        );
      if (method === "DELETE") return void c.context.splice(i, 1);
      const { updatedAt, ...change } = body;
      // Go's zero time counts as none.
      const at = instant(updatedAt);
      if (!at || at.key === instant("0001-01-01T00:00:00Z")?.key)
        throw new Refused(
          400,
          "updatedAt: when the entry was last changed, as read",
        );
      if (at.key !== instant(c.context[i].updatedAt)?.key)
        throw new Refused(
          409,
          `the entry changed since it was read: ${b}: read it again and change what it says now`,
        );
      const fresh = written(change, c, c.context[i].readers);
      const { id, owner, createdAt } = c.context[i];
      // The version moves on, also when the clock repeats or goes back.
      const next = new Date(Math.max(Date.parse(now), at.ms + 1)).toISOString();
      return asRead(
        (c.context[i] = { id, owner, createdAt, updatedAt: next, ...fresh }),
        c,
      );
    }
    case "GET mailboxes":
      return c.mailboxes;

    case "DELETE users/:name": {
      const u = c.users.find((x) => x.username === b);
      if (!u) throw new Refused(404, `no person "${b}"`);
      if (u.username === me.username)
        throw new Refused(400, "you cannot remove yourself; another admin can");
      const box = query.get("mailbox") === "true";
      if (query.get("now") === "true") {
        c.users = c.users.filter((x) => x !== u);
        if (box || u.mailboxGoes)
          c.mailboxes.mailboxes = c.mailboxes.mailboxes.filter(
            (m) => m.name !== b,
          );
        return undefined;
      }
      u.active = false;
      u.deleteAt ??= new Date(Date.now() + 20 * 24 * 3600_000).toISOString();
      if (box) u.mailboxGoes = true;
      return u;
    }
    case "POST users/:name/lock":
    case "POST users/:name/unlock": {
      const u = c.users.find((x) => x.username === b);
      if (!u) throw new Refused(404, `no person "${b}"`);
      u.active = d === "unlock";
      if (u.active) {
        delete u.deleteAt;
        delete u.mailboxGoes;
      }
      return u;
    }
    case "POST users/:name/mailbox": {
      const u = c.users.find((x) => x.username === b);
      if (!u) throw new Refused(404, `no person "${b}"`);
      if (c.mailboxes.mailboxes.some((m) => m.name === b))
        throw new Refused(409, "the mailbox exists already");
      const m = {
        name: b!,
        address: `${b}@${c.mailboxes.domain}`,
        description: u.name,
        created: now,
        used: 0,
        person: "active" as const,
        passwords: [],
      };
      c.mailboxes.mailboxes = [...c.mailboxes.mailboxes, m].sort((x, y) =>
        x.name.localeCompare(y.name),
      );
      return m;
    }
    case "DELETE users/:name/mailbox":
      find(c.mailboxes.mailboxes, b!, "mailbox");
      c.mailboxes.mailboxes = c.mailboxes.mailboxes.filter((m) => m.name !== b);
      return undefined;
    case "POST users/:name/mailbox/passwords": {
      const m = find(c.mailboxes.mailboxes, b!, "mailbox");
      const p = {
        id: String(Date.now()),
        description: String(body.description ?? ""),
        created: now,
      };
      m.passwords.push(p);
      return {
        ...p,
        secret: "mock-" + Math.random().toString(36).slice(2, 18),
      };
    }
    case "DELETE users/:name/mailbox/passwords/:id": {
      const m = find(c.mailboxes.mailboxes, b!, "mailbox");
      if (!m.passwords.some((p) => p.id === f))
        throw new Refused(404, "no such mailbox or password");
      m.passwords = m.passwords.filter((p) => p.id !== f);
      return undefined;
    }

    case "POST changes/:name/approve":
    case "POST changes/:name/reject": {
      const change = find(c.changes, b!, "change");
      if (change.phase !== "WaitingForApproval")
        throw new Refused(409, `${b} does not wait for a decision.`);
      const approved = d === "approve";
      if (approved && typeof body.revision !== "string")
        throw new Refused(
          400,
          `an approval names the revision of app ${change.app} it saw: send the change's revision`,
        );
      if (approved && body.revision !== (change.revision ?? ""))
        throw new Refused(
          409,
          `app ${change.app} changed since you looked at change ${change.name}: look at it again`,
        );
      if (approved && Array.isArray(body.checks)) {
        if (!["update", "install", "restart"].includes(change.action))
          throw new Refused(
            400,
            "checks: checks are only for update, install and restart",
          );
        change.checks = body.checks.map((k: Record<string, unknown>) => ({
          ...k,
          observed: null,
          before: null,
          at: null,
        })) as typeof change.checks;
      }
      const reason = approved ? "" : String(body.reason ?? "").trim();
      change.approval = {
        ...change.approval,
        decision: approved ? "Approved" : "Rejected",
        by: me.username,
        at: now,
        ...(reason ? { reason } : {}),
      };
      change.phase = approved ? "Succeeded" : "Rejected";
      change.startedAt = approved ? now : null;
      change.finishedAt = now;
      const made = c.deploys.find((x) => x.change === change.name);
      if (made && approved) {
        made.stage = "Ready";
        made.app = change.app;
        made.url = `https://${change.app}.example.org`;
        made.summary = `App ${change.app} runs.`;
        made.history.push({ stage: "Ready", at: now });
      }
      tell({
        type: "MODIFIED",
        kind: "ChangeRequest",
        name: change.name,
        app: change.app,
        phase: change.phase,
      });
      return change;
    }
    case "POST changes/:name/undo": {
      const done = find(c.changes, b!, "change");
      if (done.action !== "update" || done.phase !== "Succeeded")
        throw new Refused(
          409,
          `change ${b} is no update that went through: nothing to undo`,
        );
      const undo = {
        ...done,
        name: `${done.app}-update-undo-${c.changes.length}`,
        reason: `Undo of ${done.name}`,
        requester: { kind: "Human" as const, name: me.username },
        approval: {
          required: true,
          decision: "Approved",
          by: me.username,
          at: now,
        },
        task: undefined,
        createdAt: now,
        startedAt: now,
        finishedAt: now,
      };
      c.changes.unshift(undo);
      tell({
        type: "ADDED",
        kind: "ChangeRequest",
        name: undo.name,
        app: undo.app,
        phase: undo.phase,
      });
      return undo;
    }
    case "POST tasks": {
      const kind = body.kind as Cell["tasks"][number]["kind"];
      const name = `${kind}-mock-${c.tasks.length}`;
      const attachments = sent(c, body.attachments, name);
      const task: Cell["tasks"][number] = {
        name,
        kind,
        ...(attachments.length ? { attachments } : {}),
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
        proposal: null,
        stopped: null,
        steps: [{ at: now, call: "GET /v0/apps" }],
        attempt: 0,
      };
      c.tasks.unshift(task);
      tell({ type: "ADDED", kind: "Task", name: task.name, phase: task.phase });
      return task;
    }
    case "PUT backup-target": {
      // Checked for a few seconds, then in use; the mock checks nothing.
      if (c.backupTarget.check?.state === "checking")
        throw new Refused(
          409,
          "a backup target is being checked; wait for its result",
        );
      const q = body as S["BackupTargetRequest"];
      const type = q.type ?? "s3";
      const port = q.port ?? (type === "sftp" ? 22 : 445);
      const root = [
        type === "s3" ? q.bucket : type === "smb" ? q.share : "",
        q.prefix || c.backupTarget.prefix,
      ]
        .filter(Boolean)
        .join("/");
      const where =
        type === "sftp" || type === "smb"
          ? `${type}://${q.host}:${port}/${root}`
          : `${(q.endpoint ?? "").replace(/\/$/, "")}/${root}`;
      const check = {
        state: "checking" as const,
        target: where,
        at: now,
        by: me.username,
      };
      c.backupTarget = { ...c.backupTarget, check };
      setTimeout(() => {
        const t: S["BackupTarget"] = {
          configured: true,
          kind: type,
          where,
          prefix: q.prefix || c.backupTarget.prefix,
        };
        if (type === "s3")
          Object.assign(t, {
            endpoint: q.endpoint,
            region: q.region ?? "us-east-1",
            bucket: q.bucket,
            accessKey: q.accessKey,
          });
        else
          Object.assign(t, {
            endpoint: q.endpoint,
            host: q.host,
            port: type === "webdav" ? undefined : port,
            user: q.user,
            share: q.share,
            domain: q.domain,
            vendor: q.vendor,
          });
        if (type === "sftp")
          t.hostKeys = [
            "ssh-ed25519 SHA256:pUQ4gk2Hn3mXxL3W8nX5vE0dYp9n1VQ6xqzK2mR7cJo",
            "ecdsa-sha2-nistp256 SHA256:Bq2m7xW0yJ4Vh1t8LkE3sZ9rN6cU5aP2dG7fQ0iHwXk",
          ];
        c.backupTarget = {
          ...t,
          check: { ...check, state: "passed", at: new Date().toISOString() },
        };
      }, 4000);
      return c.backupTarget;
    }
    case "POST tasks/:name/proposal/approve":
    case "POST tasks/:name/reply": {
      // As the API: a reply, an approval's too, drops the proposal and sends the agent on.
      const task = find(c.tasks, b!, "task");
      const approved = path.endsWith("/approve");
      // As the API: a message while the agent works waits for its next call (E-218).
      if (task.phase === "Pending" || task.phase === "Running") {
        if (approved || body.proposal !== undefined)
          throw new Refused(409, `task ${task.name} is ${task.phase}`);
        task.queued = [
          ...(task.queued ?? []),
          { by: me.username, at: now, text: String(body.text ?? "") },
        ];
        tell({
          type: "MODIFIED",
          kind: "Task",
          name: task.name,
          phase: task.phase,
        });
        return task;
      }
      const step = approved ? body.step : body.proposal;
      if (step !== undefined && task.proposal?.step !== step)
        throw new Refused(
          409,
          `the proposal of task ${task.name} changed: look at it again`,
        );
      // The mock applies only a mail proposal; the others stay as they are.
      if (approved && task.proposal?.operation === "setMail") {
        const { host, port, username, from, tls } = task.proposal
          .values as S["Mail"];
        c.mail = {
          ...c.mail,
          configured: true,
          own: false,
          host,
          port,
          username,
          from,
          tls,
        };
      }
      const text = approved
        ? `Approved your proposal of step ${task.proposal?.step}.`
        : String(body.text ?? "");
      const attachments = sent(
        c,
        approved ? undefined : body.attachments,
        task.name,
      );
      task.proposal = null;
      task.reply = {
        by: me.username,
        at: now,
        text,
        ...(attachments.length ? { attachments } : {}),
      };
      task.phase = "Pending";
      task.finishedAt = null;
      tell({
        type: "MODIFIED",
        kind: "Task",
        name: task.name,
        phase: task.phase,
      });
      return task;
    }
    case "POST tasks/:name/stop": {
      const task = find(c.tasks, b!, "task");
      // As the API: the tasks it asked for stop with it, down to the last (E-170).
      const stop = (t: typeof task) => {
        if (t.phase === "Succeeded" || t.phase === "Failed") return;
        t.phase = "Failed";
        t.finishedAt = now;
        t.stopped = { by: me.username, at: now };
        tell({ type: "MODIFIED", kind: "Task", name: t.name, phase: t.phase });
        c.tasks.filter((x) => x.parent === t.name).forEach(stop);
      };
      stop(task);
      return task;
    }
  }
  if (method === "GET")
    throw new Refused(
      404,
      `The mock has no answer for GET ${path}. Add it in console/mock/server.ts.`,
    );
  throw new Refused(
    501,
    `The mock cell plays no ${method} ${path}. Use a real cell (make cell-up) for this.`,
  );
}

export async function json(
  req: IncomingMessage,
): Promise<Record<string, unknown>> {
  req.setEncoding("utf8"); // a character split across chunks stays whole
  let raw = "";
  for await (const chunk of req) raw += chunk;
  // As Go's decoder: null is an empty object; anything else not an object is refused.
  let v: unknown = null;
  try {
    v = raw ? JSON.parse(raw) : null;
  } catch (e) {
    throw new Refused(
      400,
      `The body is no JSON: ${e instanceof Error ? e.message : String(e)}`,
    );
  }
  if (v !== null && (typeof v !== "object" || Array.isArray(v)))
    throw new Refused(400, "The body is no JSON object.");
  return (v ?? {}) as Record<string, unknown>;
}

// The path as sent: URL parsing would resolve %2e segments the API refuses.
export const rawPath = (url = "/") => url.split(/[?#]/)[0];

export function mock(): Plugin {
  return {
    name: "mock-cell",
    transformIndexHtml: () => [
      { tag: "script", children: signedIn, injectTo: "head-prepend" },
    ],
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        const url = new URL(req.url ?? "/", "http://mock");
        const path = rawPath(req.url);
        if (!path.startsWith("/v0/")) return next();
        // The cell's domain is the one the console was opened on, as on a real cell.
        state ??= cell(
          Date.now(),
          (req.headers.host ?? "localhost")
            .replace(/:\d+$/, "")
            .replace(/^console\./, ""),
        );
        const send = (status: number, body: unknown) => {
          const text = typeof body === "string";
          res.writeHead(status, {
            "Content-Type": text
              ? "text/plain; charset=utf-8"
              : "application/json",
          });
          res.end(text ? body : JSON.stringify(body));
        };
        if (path === "/v0/events") {
          if (role === "none") return send(403, { error: noRole });
          res.writeHead(200, {
            "Content-Type": "text/event-stream",
            "Cache-Control": "no-cache",
          });
          res.write(": connected\n\n");
          streams.add(res);
          const beat = setInterval(() => res.write(": keepalive\n\n"), 15_000);
          req.on("close", () => (clearInterval(beat), streams.delete(res)));
          return;
        }
        // A running task's own stream (E-248): its model thinks, then
        // writes, a few words at a time; the turn ends and the next starts.
        const run = /^\/v0\/tasks\/([^/]+)\/stream$/.exec(path);
        if (run) {
          if (role !== "admin")
            return send(403, {
              error: "an agent reads only the transcripts of its own tasks",
            });
          const name = decodeURIComponent(run[1]!);
          res.writeHead(200, {
            "Content-Type": "text/event-stream",
            "Cache-Control": "no-cache",
          });
          const say = (e: S["RunEvent"]) =>
            res.write(`data: ${JSON.stringify(e)}\n\n`);
          say({ type: "RUN_STARTED", threadId: name, runId: `${name}-0` });
          const words = (s: string) => s.match(/(\S+\s*){1,3}/g) ?? [];
          const turn = (id: string): S["RunEvent"][] => [
            {
              type: "REASONING_MESSAGE_START",
              messageId: `${id}-reasoning`,
              role: "reasoning",
            },
            ...words(
              "The disk of m3 fills by about 2 GB a day. The logs of nextcloud grow fastest; I check whether their rotation runs before I name a cause.",
            ).map(
              (delta) =>
                ({
                  type: "REASONING_MESSAGE_CONTENT",
                  messageId: `${id}-reasoning`,
                  delta,
                }) as const,
            ),
            { type: "TEXT_MESSAGE_START", messageId: id, role: "assistant" },
            ...words(
              "The disk of m3 fills with the logs of nextcloud: their rotation stopped on Tuesday, so they grew to 41 GB.",
            ).map(
              (delta) =>
                ({
                  type: "TEXT_MESSAGE_CONTENT",
                  messageId: id,
                  delta,
                }) as const,
            ),
            { type: "REASONING_MESSAGE_END", messageId: `${id}-reasoning` },
            { type: "TEXT_MESSAGE_END", messageId: id },
          ];
          let n = 0;
          let queue: S["RunEvent"][] = [];
          const beat = setInterval(() => {
            if (!queue.length) queue = turn(`${name}-m${n++}`);
            say(queue.shift()!);
          }, 250);
          req.on("close", () => clearInterval(beat));
          return;
        }
        // A followed log: its end, then a new line every second or two. Like
        // the API (after 15 minutes), it ends after a while: here 90 seconds.
        const logs = /^\/v0\/apps\/([^/]+)\/logs$/.exec(path);
        if (logs && url.searchParams.get("follow") === "true") {
          const app = decodeURIComponent(logs[1]!);
          res.writeHead(200, {
            "Content-Type": "text/plain; charset=utf-8",
            "Cache-Control": "no-cache",
          });
          const n = Math.min(40, Number(url.searchParams.get("tail") ?? 40));
          let i = 0;
          for (; i < n; i++)
            res.write(
              logLine(app, Date.now() - (n - i) * 7000, i, false) + "\n",
            );
          const next = () =>
            (beat = setTimeout(
              () => (
                res.write(logLine(app, Date.now(), i++, false) + "\n"),
                next()
              ),
              700 + Math.random() * 1600,
            ));
          let beat = setTimeout(next, 0);
          const end = setTimeout(() => (clearTimeout(beat), res.end()), 90_000);
          req.on("close", () => (clearTimeout(beat), clearTimeout(end)));
          return;
        }
        // A recording: the mock has no speech model, so it hears as many
        // words of a set line as the recording (16 kHz WAV) is long, as one
        // sentence, after a CPU's moment.
        if (path === "/v0/transcriptions" && req.method === "POST") {
          if (role !== "admin")
            return send(403, { error: "Only an admin speaks to Ops." });
          let size = 0;
          for await (const chunk of req) size += (chunk as Uint8Array).length;
          if (!size) return send(400, { error: "the recording is empty" });
          const words =
            "Why did the notes app restart last night, and is the backup from this morning complete?".split(
              " ",
            );
          const seconds = (size - 44) / 32_000;
          const text = words
            .slice(0, Math.max(1, Math.round(seconds * 2.2)))
            .join(" ");
          return void setTimeout(
            () =>
              send(200, { text, segments: [{ start: 0, end: seconds, text }] }),
            400,
          );
        }
        // An answer read aloud (E-210): a rising tone, a second per 15 words.
        if (path === "/v0/speech" && req.method === "POST") {
          if (role !== "admin")
            return send(403, {
              error: "Only an admin has answers read aloud.",
            });
          let body = "";
          for await (const chunk of req) body += chunk;
          const text = String(JSON.parse(body || "{}").text ?? "").trim();
          if (!text) return send(400, { error: "the text is empty" });
          const rate = 16_000;
          const n = Math.round(
            rate * Math.min(10, Math.max(1, text.split(/\s+/).length / 15)),
          );
          const wav = Buffer.alloc(44 + 2 * n);
          wav.write("RIFF", 0);
          wav.writeUInt32LE(36 + 2 * n, 4);
          wav.write("WAVEfmt ", 8);
          wav.writeUInt32LE(16, 16);
          wav.writeUInt16LE(1, 20);
          wav.writeUInt16LE(1, 22);
          wav.writeUInt32LE(rate, 24);
          wav.writeUInt32LE(2 * rate, 28);
          wav.writeUInt16LE(2, 32);
          wav.writeUInt16LE(16, 34);
          wav.write("data", 36);
          wav.writeUInt32LE(2 * n, 40);
          for (let i = 0; i < n; i++)
            wav.writeInt16LE(
              Math.round(
                3000 *
                  Math.sin((2 * Math.PI * (220 + (220 * i) / n) * i) / rate),
              ),
              44 + 2 * i,
            );
          res.writeHead(200, { "Content-Type": "audio/wav" });
          return void setTimeout(() => res.end(wav), 600);
        }
        // A file for the next message (E-209), typed by its content as the API does.
        if (path === "/v0/attachments" && req.method === "POST") {
          if (role !== "admin")
            return send(403, { error: "Only an admin sends files to Ops." });
          const chunks: Uint8Array[] = [];
          for await (const chunk of req) chunks.push(chunk as Uint8Array);
          const data = Buffer.concat(chunks);
          if (!data.length) return send(400, { error: "the file is empty" });
          if (data.length > 5 << 20)
            return send(413, { error: "a file has at most 5 MiB" });
          const mediaType = fileType(data);
          if (!mediaType)
            return send(415, {
              error:
                "an agent reads images (PNG, JPEG, GIF, WebP), PDFs and UTF-8 text",
            });
          if (mediaType === "text/plain" && data.length > 32 << 10)
            return send(413, {
              error: "a text file has at most 32 KiB: the model reads it whole",
            });
          const id = Math.random().toString(36).slice(2, 14);
          const name =
            (url.searchParams.get("name") ?? "").split(/[/\\]/).pop()!.trim() ||
            "file";
          state.files[id] = { id, name, mediaType, size: data.length, data };
          return send(201, { id, name, mediaType, size: data.length });
        }
        const file = /^\/v0\/tasks\/([^/]+)\/attachments\/([^/]+)$/.exec(path);
        if (file && req.method === "GET") {
          if (role !== "admin")
            return send(403, {
              error: "Only an admin reads the files sent to Ops.",
            });
          const [task, id] = [
            decodeURIComponent(file[1]!),
            decodeURIComponent(file[2]!),
          ];
          const f = state.files[id];
          if (
            !state.tasks.some((t) => t.name === task) ||
            !f ||
            f.task !== task
          )
            return send(404, {
              error: `task ${task} has no file ${id} (any more)`,
            });
          res.writeHead(200, {
            "Content-Type":
              f.mediaType === "text/plain"
                ? "text/plain; charset=utf-8"
                : f.mediaType,
          });
          return void res.end(f.data);
        }
        try {
          const method = req.method ?? "GET";
          // An upload's body is an archive, not JSON: the mock drops it.
          const upload = path === "/v0/deploys/upload";
          if (upload) await new Promise((done) => req.on("end", done).resume());
          const out = answer(
            state,
            method,
            path,
            url.searchParams,
            method === "GET" || upload ? {} : await json(req),
          );
          if (out === undefined) {
            res.writeHead(204).end();
            return;
          }
          const created =
            method === "POST" &&
            /^\/v0\/(tasks|context$|users\/[^/]+\/mailbox|deploys(\/upload|\/[^/]+\/again)?$|models\/keys$)/.test(
              path,
            );
          send(
            created
              ? 201
              : method === "POST" && path.startsWith("/v0/deploys/")
                ? 202
                : 200,
            out,
          );
        } catch (e) {
          if (!(e instanceof Refused)) server.config.logger.error(String(e));
          send(e instanceof Refused ? e.status : 500, {
            error: e instanceof Error ? e.message : String(e),
          });
        }
      });
    },
  };
}
