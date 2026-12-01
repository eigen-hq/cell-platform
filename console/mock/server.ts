// `npm run mock`: the console without a cell. A Vite plugin answers the
// platform API (/v0/*) from the made-up cell in data.ts and signs the page in
// with a token that is no token, so design work needs no cluster. Reads are
// complete; of the writes only a decision on a change, starting or stopping
// a task, the mailboxes and a new backup target are played, in memory. Every
// other write says so.
import type { IncomingMessage, ServerResponse } from "node:http";
import type { Plugin } from "vite";
import { cell, usage, type Cell } from "./data.ts";
import type { components } from "../src/lib/api/schema";

type S = components["schemas"];

const role = process.env.MOCK_ROLE === "viewer" ? "viewer" : "admin";
const me = { username: role === "admin" ? "anna" : "paul", role, groups: [role === "admin" ? "cell-admins" : "cell-viewers"] };

// The token the console's login would have stored. It expires never and was
// "obtained" long ago, so the client neither logs in nor treats it as new.
const signedIn = `sessionStorage.setItem("cell.tokens", JSON.stringify({ access: "mock", idToken: "", expires: 8.64e15, obtained: 0 }));`;

class Refused extends Error {
  constructor(
    readonly status: number,
    message: string,
  ) {
    super(message);
  }
}

let state: Cell | undefined;
const streams = new Set<ServerResponse>();
const tell = (e: object) => streams.forEach((s) => s.write(`data: ${JSON.stringify(e)}\n\n`));

function find<T extends { name: string }>(list: T[], name: string, what: string): T {
  const hit = list.find((x) => x.name === name);
  if (!hit) throw new Refused(404, `There is no ${what} ${name}.`);
  return hit;
}

// The i-th line of a made-up log: requests, now and then a slow one;
// Vaultwarden fails at its config, the run before a crash ends in it.
const pages = ["/", "/login", "/api/v1/status", "/assets/app.js", "/index.php/apps/files"];
function logLine(app: string, t: number, i: number, previous: boolean): string {
  const ts = new Date(t).toISOString();
  if (app === "vaultwarden")
    return i % 4 === 3
      ? `${ts} ERROR [vaultwarden::config] Error loading config: ADMIN_TOKEN is plain text. Since 1.36 it must be an Argon2 PHC string; hash it with 'vaultwarden hash' and set the result. at src/config.rs:1182 in vaultwarden::config::Config::load <- vaultwarden::main <- core::ops::function::FnOnce::call_once`
      : `${ts} INFO  [rocket::server] GET /alive answered 500 in ${2 + (i % 5)} ms`;
  if (previous) return i === 39 ? `${ts} FATAL php-fpm child 2211 exited on signal 9 (SIGKILL) after 61.2 s` : `${ts} WARN  preview generator holds ${380 + i * 3} MiB`;
  return i % 9 === 8 ? `${ts} WARN  slow request ${600 + ((i * 37) % 400)} ms GET ${pages[i % pages.length]}` : `${ts} INFO  request served 200 GET ${pages[i % pages.length]} in ${8 + ((i * 13) % 40)} ms`;
}

// A usage span ends at end, or now.
const end = (q: URLSearchParams) => (q.get("end") ? Date.parse(q.get("end")!) : Date.now());

function answer(c: Cell, method: string, path: string, query: URLSearchParams, body: Record<string, unknown>): unknown {
  const [, , a, b, d, e, f] = path.split("/").map(decodeURIComponent); // /v0/<a>/<b>/<d>/<e>/<f>
  const now = new Date().toISOString();
  // models/usage is the one path whose second part is no name.
  const key = `${method} ${[a, b && (a === "models" ? b : ":name"), d, e, f && ":id"].filter(Boolean).join("/")}`;
  switch (key) {
    case "GET whoami":
      return me;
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
      return Array.from({ length: 40 }, (_, i) => logLine(b!, Date.now() - (40 - i) * 7000, i, query.get("previous") === "true")).join("\n");
    case "GET apps/:name/usage":
      return usage(end(query), query.get("range") ?? "24h", b === "nextcloud" ? 0.5 : 0.08, (b === "nextcloud" ? 470 : 180) * 1024 ** 2);
    case "GET nodes":
      return c.nodes;
    case "GET nodes/:name/usage": {
      const n = find(c.nodes, b!, "machine");
      return usage(end(query), query.get("range") ?? "24h", n.cpuUsed ?? 1, n.memoryUsed ?? 0);
    }
    case "GET changes":
      return c.changes.filter((x) => !query.get("app") || x.app === query.get("app"));
    case "GET changes/:name":
      return find(c.changes, b!, "change");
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
    case "GET mailboxes":
      return c.mailboxes;

    case "POST users/:name/mailbox": {
      const u = c.users.find((x) => x.username === b);
      if (!u) throw new Refused(404, `no person "${b}"`);
      if (c.mailboxes.mailboxes.some((m) => m.name === b)) throw new Refused(409, "the mailbox exists already");
      const m = { name: b!, address: `${b}@${c.mailboxes.domain}`, description: u.name, created: now, used: 0, person: "active" as const, passwords: [] };
      c.mailboxes.mailboxes = [...c.mailboxes.mailboxes, m].sort((x, y) => x.name.localeCompare(y.name));
      return m;
    }
    case "DELETE users/:name/mailbox":
      find(c.mailboxes.mailboxes, b!, "mailbox");
      c.mailboxes.mailboxes = c.mailboxes.mailboxes.filter((m) => m.name !== b);
      return undefined;
    case "POST users/:name/mailbox/passwords": {
      const m = find(c.mailboxes.mailboxes, b!, "mailbox");
      const p = { id: String(Date.now()), description: String(body.description ?? ""), created: now };
      m.passwords.push(p);
      return { ...p, secret: "mock-" + Math.random().toString(36).slice(2, 18) };
    }
    case "DELETE users/:name/mailbox/passwords/:id": {
      const m = find(c.mailboxes.mailboxes, b!, "mailbox");
      if (!m.passwords.some((p) => p.id === f)) throw new Refused(404, "no such mailbox or password");
      m.passwords = m.passwords.filter((p) => p.id !== f);
      return undefined;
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
    case "PUT backup-target": {
      // Checked for a few seconds, then in use; the mock checks nothing.
      if (c.backupTarget.check?.state === "checking") throw new Refused(409, "a backup target is being checked; wait for its result");
      const q = body as S["BackupTargetRequest"];
      const type = q.type ?? "s3";
      const port = q.port ?? (type === "sftp" ? 22 : 445);
      const root = [type === "s3" ? q.bucket : type === "smb" ? q.share : "", q.prefix || c.backupTarget.prefix].filter(Boolean).join("/");
      const where = type === "sftp" || type === "smb" ? `${type}://${q.host}:${port}/${root}` : `${(q.endpoint ?? "").replace(/\/$/, "")}/${root}`;
      const check = { state: "checking" as const, target: where, at: now, by: me.username };
      c.backupTarget = { ...c.backupTarget, check };
      setTimeout(() => {
        const t: S["BackupTarget"] = { configured: true, kind: type, where, prefix: q.prefix || c.backupTarget.prefix };
        if (type === "s3") Object.assign(t, { endpoint: q.endpoint, region: q.region ?? "us-east-1", bucket: q.bucket, accessKey: q.accessKey });
        else Object.assign(t, { endpoint: q.endpoint, host: q.host, port: type === "webdav" ? undefined : port, user: q.user, share: q.share, domain: q.domain, vendor: q.vendor });
        if (type === "sftp") t.hostKeys = ["ssh-ed25519 SHA256:pUQ4gk2Hn3mXxL3W8nX5vE0dYp9n1VQ6xqzK2mR7cJo", "ecdsa-sha2-nistp256 SHA256:Bq2m7xW0yJ4Vh1t8LkE3sZ9rN6cU5aP2dG7fQ0iHwXk"];
        c.backupTarget = { ...t, check: { ...check, state: "passed", at: new Date().toISOString() } };
      }, 4000);
      return c.backupTarget;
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

async function json(req: IncomingMessage): Promise<Record<string, unknown>> {
  let raw = "";
  for await (const chunk of req) raw += chunk;
  return raw ? (JSON.parse(raw) as Record<string, unknown>) : {};
}

export function mock(): Plugin {
  return {
    name: "mock-cell",
    transformIndexHtml: () => [{ tag: "script", children: signedIn, injectTo: "head-prepend" }],
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        const url = new URL(req.url ?? "/", "http://mock");
        if (!url.pathname.startsWith("/v0/")) return next();
        // The cell's domain is the one the console was opened on, as on a real cell.
        state ??= cell(Date.now(), (req.headers.host ?? "localhost").replace(/:\d+$/, "").replace(/^console\./, ""));
        if (url.pathname === "/v0/events") {
          res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
          res.write(": connected\n\n");
          streams.add(res);
          const beat = setInterval(() => res.write(": keepalive\n\n"), 15_000);
          req.on("close", () => (clearInterval(beat), streams.delete(res)));
          return;
        }
        // A followed log: its end, then a new line every second or two. Like
        // the API (after 15 minutes), it ends after a while: here 90 seconds.
        const logs = /^\/v0\/apps\/([^/]+)\/logs$/.exec(url.pathname);
        if (logs && url.searchParams.get("follow") === "true") {
          const app = decodeURIComponent(logs[1]!);
          res.writeHead(200, { "Content-Type": "text/plain; charset=utf-8", "Cache-Control": "no-cache" });
          const n = Math.min(40, Number(url.searchParams.get("tail") ?? 40));
          let i = 0;
          for (; i < n; i++) res.write(logLine(app, Date.now() - (n - i) * 7000, i, false) + "\n");
          const next = () => (beat = setTimeout(() => (res.write(logLine(app, Date.now(), i++, false) + "\n"), next()), 700 + Math.random() * 1600));
          let beat = setTimeout(next, 0);
          const end = setTimeout(() => (clearTimeout(beat), res.end()), 90_000);
          req.on("close", () => (clearTimeout(beat), clearTimeout(end)));
          return;
        }
        const send = (status: number, body: unknown) => {
          const text = typeof body === "string";
          res.writeHead(status, { "Content-Type": text ? "text/plain; charset=utf-8" : "application/json" });
          res.end(text ? body : JSON.stringify(body));
        };
        try {
          const method = req.method ?? "GET";
          const out = answer(state, method, url.pathname, url.searchParams, method === "GET" ? {} : await json(req));
          if (out === undefined) {
            res.writeHead(204).end();
            return;
          }
          send(method === "POST" && /^\/v0\/(tasks|users\/[^/]+\/mailbox)/.test(url.pathname) ? 201 : 200, out);
        } catch (e) {
          if (!(e instanceof Refused)) server.config.logger.error(String(e));
          send(e instanceof Refused ? e.status : 500, { error: e instanceof Error ? e.message : String(e) });
        }
      });
    },
  };
}
