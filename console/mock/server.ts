// `npm run mock`: the console without a cell. A Vite plugin answers the
// platform API (/v0/*) from the made-up cell in data.ts and signs the page in
// with a token that is no token, so design work needs no cluster. Reads are
// complete; of the writes only a decision on a change, starting or stopping
// a task and the steps of a deploy are played, in memory. Every other write
// says so.
import type { IncomingMessage, ServerResponse } from "node:http";
import type { Plugin } from "vite";
import { cell, usage, type Cell } from "./data.ts";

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

function answer(c: Cell, method: string, path: string, query: URLSearchParams, body: Record<string, unknown>): unknown {
  const [, , a, b, d] = path.split("/").map(decodeURIComponent); // /v0/<a>/<b>/<d>
  const now = new Date().toISOString();
  // models/usage is the one path whose second part is no name.
  const key = `${method} ${[a, b && (a === "models" ? b : ":name"), d].filter(Boolean).join("/")}`;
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
    case "GET deploys":
      return c.deploys;
    case "GET deploys/:name":
      return find(c.deploys, b!, "deploy");
    case "GET deploys/:name/files": {
      const deploy = find(c.deploys, b!, "deploy");
      const path = query.get("path") ?? "";
      if (path.endsWith(".env")) return { path, text: "MAIL_PASSWORD=\nTRACKER_TOKEN=\n", withheld: "An env file is sent with its names only." };
      return { path, text: deploy.input.text ?? `# ${path} of ${deploy.name}\nFROM node:24-alpine\nWORKDIR /app\nCOPY . .\nRUN npm ci\nEXPOSE 3000\nCMD ["node", "server.js"]\n` };
    }

    // A deploy's steps, played at once: read, started, credentials entered.
    case "POST deploys":
    case "POST deploys/:name": {
      if (b && b !== "upload") throw new Refused(404, `The mock has no POST ${path}.`);
      const kind = (b ? "upload" : body.kind) as Cell["deploys"][number]["input"]["kind"];
      const text = (k: string) => (typeof body[k] === "string" ? (body[k] as string) : undefined);
      const input = b ? { kind, file: query.get("file") ?? "upload.zip" } : { kind, url: text("url"), ref: text("ref"), path: text("path"), text: text("text"), catalog: text("catalog"), app: text("app") };
      const name = String(input.file ?? input.url ?? input.catalog ?? input.app ?? kind).split(/[/:@.]/).filter(Boolean).at(kind === "upload" ? 0 : -1) ?? kind;
      const proposed = name.toLowerCase().replace(/[^a-z0-9-]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 40) || "app";
      const deploy: Cell["deploys"][number] = {
        name: `${proposed}-${Math.random().toString(36).slice(2, 6)}`,
        input,
        requester: { kind: "Human", name: me.username },
        cancelled: false,
        revision: 0,
        stage: "Understood",
        summary: "The mock read it as an app with a Dockerfile that listens on port 8080.",
        proposedName: proposed,
        detected: { kind: "dockerfile", path: "Dockerfile", port: 8080 },
        manifest: null,
        history: [{ stage: "Reading", at: now }, { stage: "Understood", at: now }],
        createdAt: now,
        credentials: [],
        ...(query.get("again") ? { start: { ...find(c.deploys, query.get("again")!, "deploy").start!, at: now, follows: query.get("again")! }, stage: "Build" as const } : {}),
      };
      c.deploys.unshift(deploy);
      return deploy;
    }
    case "POST deploys/:name/start": {
      const deploy = find(c.deploys, b!, "deploy");
      if (deploy.stage !== "Understood" || deploy.start) throw new Refused(409, `${b} is not waiting for its start.`);
      const mode = body.mode === "personal" ? "personal" : "company";
      deploy.start = { by: me.username, at: now, name: String(body.name), mode, ...(mode === "personal" ? { owner: me.username } : {}) };
      deploy.stage = mode === "company" ? "WaitingForApproval" : "Build";
      deploy.history.push({ stage: deploy.stage, at: now });
      return deploy;
    }
    case "POST deploys/:name/cancel": {
      const deploy = find(c.deploys, b!, "deploy");
      if (deploy.stage === "Ready" || deploy.stage === "Failed") throw new Refused(409, `${b} has ended.`);
      deploy.cancelled = true;
      deploy.stage = "Cancelled";
      deploy.history.push({ stage: "Cancelled", at: now, note: `cancelled by ${me.username}` });
      return deploy;
    }
    case "POST deploys/:name/again": {
      const old = find(c.deploys, b!, "deploy");
      if (c.deploys.some((x) => x.start?.follows === old.name)) throw new Refused(409, `${b} ran again already.`);
      const deploy = { ...old, name: `${old.start?.name ?? old.name}-${Math.random().toString(36).slice(2, 6)}`, stage: "Reading" as const, summary: "", question: undefined, detected: undefined, app: undefined, appUID: undefined, cancelled: false, createdAt: now, history: [{ stage: "Reading", at: now }], ...(old.start ? { start: { ...old.start, at: now, follows: old.name, ...(old.appUID ? { appUID: old.appUID } : {}) } } : {}) };
      if (typeof body.text === "string" && body.text) deploy.input = { ...old.input, text: body.text };
      c.deploys.unshift(deploy);
      return deploy;
    }
    case "PUT deploys/:name/credentials": {
      const deploy = find(c.deploys, b!, "deploy");
      if (!deploy.start || deploy.cancelled) throw new Refused(409, `${b} is not started or cancelled.`);
      const values = (body.values ?? {}) as Record<string, string>;
      for (const k of Object.keys(values)) {
        const cred = deploy.credentials.find((x) => x.name === k);
        if (!cred) throw new Refused(400, `${k} is none of the deploy's credentials.`);
        cred.set = true; // the mock keeps no value, as the platform returns none
      }
      if (deploy.stage === "WaitingForYou" && deploy.credentials.every((x) => x.set)) {
        deploy.stage = "Start";
        delete deploy.question;
        deploy.history.push({ stage: "Start", at: now, note: "Credentials entered." });
      }
      return null;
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
        const send = (status: number, body: unknown) => {
          const text = typeof body === "string";
          res.writeHead(status, { "Content-Type": text ? "text/plain; charset=utf-8" : "application/json" });
          res.end(text ? body : JSON.stringify(body));
        };
        try {
          const method = req.method ?? "GET";
          // An upload's body is an archive, not JSON: the mock drops it.
          const upload = url.pathname === "/v0/deploys/upload";
          if (upload) await new Promise((done) => req.on("end", done).resume());
          const body = method === "GET" || upload ? {} : await json(req);
          const result = answer(state, method, url.pathname, url.searchParams, body);
          const created = method === "POST" && (url.pathname === "/v0/tasks" || /^\/v0\/deploys(\/upload|\/[^/]+\/again)?$/.test(url.pathname));
          if (result === null) {
            res.writeHead(204);
            res.end();
          } else send(created ? 201 : method === "POST" && url.pathname.startsWith("/v0/deploys/") ? 202 : 200, result);
        } catch (e) {
          if (!(e instanceof Refused)) server.config.logger.error(String(e));
          send(e instanceof Refused ? e.status : 500, { error: e instanceof Error ? e.message : String(e) });
        }
      });
    },
  };
}
