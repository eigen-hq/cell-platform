// What a deploy's stage means to a person and what they can do at it
// (api/openapi.yaml, Deploy): start it, answer it, enter its credentials,
// cancel it or run it again.
import type { components } from "./api/schema";
import type { Tone } from "./phase";
import type { IconName } from "./ui/icons";

export type Deploy = components["schemas"]["Deploy"];

const stages: Record<Deploy["stage"], [string, Tone]> = {
  Queued: ["Queued", "wait"],
  Reading: ["Reading", "wait"],
  Understood: ["Waits for its start", "wait"],
  WaitingForYou: ["Waits for you", "bad"],
  Build: ["Preparing", "wait"],
  Start: ["Installing", "wait"],
  Check: ["Checking", "wait"],
  Ready: ["Running", "ok"],
  WaitingForApproval: ["Ready to install", "wait"],
  Failed: ["Failed", "bad"],
  Cancelled: ["Cancelled", "none"],
};

/** A stage of the deploy's history in words. */
export const stageLabel = (s: string) => stages[s as Deploy["stage"]]?.[0] ?? s;

export const deployState = (d: Deploy) => {
  const [label, tone] = stages[d.stage];
  return { label, tone };
};

/** The deploy ended: it neither runs nor waits for anyone. */
export const ended = (d: Deploy) => d.stage === "Ready" || d.stage === "Failed" || d.stage === "Cancelled";

/** Waits for a person to name it and say who it is for. */
export const startable = (d: Deploy) => d.stage === "Understood" && !d.start;

/** Credentials can be entered once it is started and until it is cancelled. */
export const takesCredentials = (d: Deploy) => !!d.start && !d.cancelled && d.credentials.length > 0;

/** The credentials the deploy still waits for. */
export const missing = (d: Deploy) => d.credentials.filter((c) => !c.set);

/**
 * How the deploy runs again (E-195): read anew, with a new version of its
 * file, with new files, or not at all (catalog apps update from the catalog).
 */
export function again(d: Deploy): "read" | "text" | "files" | "none" {
  if (!ended(d) || d.input.kind === "catalog") return "none";
  if (d.input.kind === "upload") return "files";
  if (d.input.kind === "compose" || d.input.kind === "manifest") return "text";
  return "read";
}

/** What was given, in a few words. */
export function given(d: Deploy): string {
  const i = d.input;
  switch (i.kind) {
    case "git":
      return [i.url?.replace(/^https:\/\//, ""), i.ref && `@ ${i.ref}`, i.path && `in ${i.path}`].filter(Boolean).join(" ");
    case "image":
      return i.url ?? "an image";
    case "upload":
      return i.file || "uploaded files";
    case "compose":
      return "a Compose file";
    case "manifest":
      return "a manifest";
    case "catalog":
      return `${i.catalog} from the catalog`;
    case "app":
      return `personal app ${i.app}`;
  }
}

/**
 * The app's latest deploy: the newest that made this app, by its uid, not
 * an earlier app of the name (deploys come newest first), then each that
 * ran it again since, also one that failed before it changed the app.
 */
// A deploy that put its app in place records its uid: Deploy and appUID
// reach main and the cells in one pull request, so no cell holds an older
// Ready deploy without one.
export function madeBy(deploys: Deploy[], uid: string) {
  let d = deploys.find((x) => (x.appUID || x.start?.appUID) === uid);
  for (let next; d && (next = deploys.find((x) => x.start?.follows === d!.name)); ) d = next;
  return d;
}

/** What a link in the box is: an https link is a repository, anything else an image. */
/** The deploy a person's call made: only an agent's call is kept as a proposal (202, E-319). */
export const made = (x: Deploy | components["schemas"]["TaskProposal"]): Deploy => {
  if ("name" in x) return x;
  throw new Error(`The platform kept a proposal of ${x.operation} instead of making the deploy.`);
};

/** What a person typed: a repository's link, an image, or an app's name (E-319), which has no slash, colon, dot or @. */
export const linkKind = (s: string): "git" | "image" | "name" => (/^https?:\/\//i.test(s.trim()) ? "git" : /[/:.@]/.test(s.trim()) ? "image" : "name");

/** What is wrong with a file for the upload, or nothing: the API takes these archives up to 100 MB. */
export const uploadProblem = (f: { name: string; size: number }) =>
  !/\.(zip|tar\.gz|tgz)$/i.test(f.name) ? `${f.name} is no .zip, .tar.gz or .tgz archive.` : f.size > 100 * 1024 ** 2 ? `${f.name} is larger than 100 MB.` : "";

/** A pasted file is a Compose file when it has services at its top (an App manifest or its bare spec has none), else a manifest. */
export const fileKind = (text: string): "manifest" | "compose" => {
  // A document marker reads as blanks, so a mapping after it on its line counts.
  text = text.replace(/^---(?=\s|$)/gm, "   ");
  const first = /^([ \t]*)[^\s#-]/m.exec(text);
  if (!first) return "manifest";
  const pad = first[1] ?? "";
  if (text[first.index + pad.length] !== "{") {
    return new RegExp(`^${pad}["']?services["']?[ \\t]*:`, "m").test(text) ? "compose" : "manifest";
  }
  // ponytail: braces inside quoted strings count too; a YAML parser if that misleads.
  let depth = 0;
  for (let i = first.index; i < text.length; i++) {
    const ch = text[i];
    if (ch === "{" || ch === "[") depth++;
    else if (ch === "}" || ch === "]") depth--;
    if (depth === 1 && (ch === "{" || ch === ",") && /^\s*["']?services["']?\s*:/.test(text.slice(i + 1, i + 40))) return "compose";
  }
  return "manifest";
};

// The setup a person chooses before the start (E-255): building blocks as
// switches, sign-in, ways in, storage, settings and secrets. The page edits
// a draft; only what differs from what the platform found goes to the API.
export type Setup = components["schemas"]["DeploySetup"];
export type BlockKey = "database" | "cache" | "bucket" | "turn" | "models";
export type Engine = NonNullable<NonNullable<Setup["database"]>["engine"]>;
export type Login = NonNullable<Setup["login"]>;

/** The building blocks in a person's words, with the variables the app reads them from by default. */
export const BLOCKS: { key: BlockKey; title: string; text: string; env: string; keyEnv?: string; icon: IconName }[] = [
  { key: "database", title: "Database", text: "A database of its own: PostgreSQL, MariaDB or MySQL.", env: "DATABASE_URL", icon: "database" },
  { key: "cache", title: "Cache", text: "A Redis-compatible cache of its own.", env: "REDIS_URL", icon: "bolt" },
  { key: "bucket", title: "Bucket", text: "An S3 bucket of its own; its name goes to S3_BUCKET, its key to AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY.", env: "AWS_ENDPOINT_URL", icon: "box" },
  { key: "turn", title: "Calls", text: "The cell's TURN server, so audio and video get through firewalls.", env: "TURN_ICE_SERVERS", keyEnv: "TURN_SECRET", icon: "phone" },
  { key: "models", title: "AI models", text: "The cell's models through an OpenAI-compatible API, with a key of its own.", env: "OPENAI_BASE_URL", keyEnv: "OPENAI_API_KEY", icon: "spark" },
];

export const ENGINES: readonly (readonly [Engine, string])[] = [
  ["postgres", "PostgreSQL"],
  ["mariadb", "MariaDB"],
  ["mysql", "MySQL"],
];

export const LOGINS: readonly (readonly [Login, string])[] = [
  ["proxy", "The cell's login in front"],
  ["oidc", "The app signs in with cell accounts"],
  ["none", "Open"],
];

export type Draft = {
  blocks: Record<BlockKey, { use: boolean; env: string; keyEnv: string }>;
  engine: Engine;
  login: Login;
  ports: { port: string; protocol: "TCP" | "UDP"; description: string }[];
  hosts: { subdomain: string; kind: "http" | "tcp"; port: string }[];
  storage: { path: string; size: string }[];
  settings: { name: string; value: string }[];
  secrets: { name: string; description: string }[];
};

/** A size in GiB, as people type it, from a Kubernetes quantity. */
const gib = (q?: string) => {
  const m = /^(\d+(?:\.\d+)?)(Gi|Mi|Ti)?$/.exec(q ?? "");
  if (!m) return q ?? "";
  const n = Number(m[1]) * (m[2] === "Mi" ? 1 / 1024 : m[2] === "Ti" ? 1024 : m[2] ? 1 : 1 / 1024 ** 3);
  return String(Math.round(n * 100) / 100);
};

/** The draft a person starts from: what the platform found, or nothing switched on. */
export function draftOf(found?: Setup): Draft {
  const block = (b: (typeof BLOCKS)[number]) => ({ use: !!found?.[b.key]?.use, env: b.env, keyEnv: b.keyEnv ?? "" });
  return {
    blocks: Object.fromEntries(BLOCKS.map((b) => [b.key, block(b)])) as Draft["blocks"],
    engine: found?.database?.engine || "postgres",
    login: found?.login || "proxy",
    ports: (found?.ports ?? []).map((p) => ({ port: String(p.port), protocol: p.protocol ?? "TCP", description: p.description ?? "" })),
    hosts: (found?.hosts ?? []).map((h) => ({ subdomain: h.subdomain, kind: h.kind ?? "http", port: h.port ? String(h.port) : "" })),
    storage: (found?.storage ?? []).map((s) => ({ path: s.path, size: gib(s.size) })),
    settings: (found?.settings ?? []).map((s) => ({ name: s.name, value: s.value ?? "" })),
    secrets: (found?.secrets ?? []).map((s) => ({ name: s.name, description: s.description ?? "" })),
  };
}

export const ENV_NAME = /^[A-Za-z_][A-Za-z0-9_]*$/;
// The API's rule for a name that holds a secret (internal/cell/secrets.go, secretWords).
const SECRET_WORDS = /(secret|credential|creds|passw|passphrase|pwd|token|salt|authorization|header[-_]?value|(api|access|auth|priv(ate)?|client|service|account|db|database|app|master|encryption|signing|session|jwt|hmac)[-_]?key|(\b|[_.-])pass\b)/i;
/** A setting of this name holds a secret: the API takes it only as a secret, entered after the start (E-257). */
export const secretName = (name: string) => SECRET_WORDS.test(name) || /[a-z]Pass\b/.test(name);
export const SUBDOMAIN = /^[a-z]([a-z0-9-]*[a-z0-9])?$/;
const portOK = (s: string) => /^\d+$/.test(s) && +s >= 1 && +s <= 65535;

/** What is wrong with the draft, in a person's words; empty when it can go. */
export function draftProblems(d: Draft, personal: boolean): string[] {
  const out: string[] = [];
  const dup = (keys: string[]) => keys.find((k, i) => k && keys.indexOf(k) !== i);
  for (const b of BLOCKS) {
    const x = d.blocks[b.key];
    if (x.use && (!ENV_NAME.test(x.env) || (b.keyEnv && !ENV_NAME.test(x.keyEnv)))) out.push(`${b.title}: a variable name has letters, digits and _ only.`);
  }
  if (!personal) {
    if (d.ports.some((p) => !portOK(p.port))) out.push("A port is a number from 1 to 65535.");
    if (dup(d.ports.map((p) => `${p.port}/${p.protocol}`))) out.push("A port is listed twice.");
    if (d.hosts.some((h) => !SUBDOMAIN.test(h.subdomain) || (h.port && !portOK(h.port)))) out.push("A name starts with a letter and has lowercase letters, digits and dashes; its port is a number.");
    if (d.hosts.some((h) => h.kind === "tcp" && !h.port)) out.push("A TLS stream needs the port it goes to.");
    if (dup(d.hosts.map((h) => h.subdomain))) out.push("A name is listed twice.");
  }
  if (d.storage.some((s) => !s.path.startsWith("/") || !(Number(s.size) > 0))) out.push("A folder starts with / and has a size above 0 GiB.");
  if (dup(d.storage.map((s) => s.path))) out.push("A folder is listed twice.");
  if (d.settings.some((s) => !ENV_NAME.test(s.name))) out.push("A setting's name has letters, digits and _ only, not first a digit.");
  for (const s of d.settings) if (s.value && secretName(s.name)) out.push(`${s.name} looks like a secret: make it one, so nobody reads it back.`);
  if (dup(d.settings.map((s) => s.name))) out.push("A setting is listed twice.");
  if (d.secrets.some((s) => !ENV_NAME.test(s.name))) out.push("A secret's name has letters, digits and _ only, not first a digit.");
  if (dup(d.secrets.map((s) => s.name))) out.push("A secret is listed twice.");
  return out;
}

/**
 * The setup to send: what the person changed against what the platform
 * found, or nothing. Without a found manifest a block switched off is not
 * chosen, so the rules or the packer may still add it.
 */
export function setupFrom(found: Setup | undefined, d: Draft, personal: boolean): Setup | undefined {
  const out: Setup = {};
  for (const b of BLOCKS) {
    if (personal && b.key === "models") continue;
    const x = d.blocks[b.key];
    const was = !!found?.[b.key]?.use;
    const named = x.use && (x.env !== b.env || (b.keyEnv ?? "") !== x.keyEnv);
    const engine = b.key === "database" && x.use && d.engine !== (found?.database?.engine || "postgres");
    if (x.use !== was || named || engine) {
      out[b.key] = {
        use: x.use,
        ...(x.use && x.env !== b.env ? { env: x.env } : {}),
        ...(x.use && b.keyEnv && x.keyEnv !== b.keyEnv ? { keyEnv: x.keyEnv } : {}),
        ...(b.key === "database" && x.use && d.engine !== "postgres" ? { engine: d.engine } : {}),
      };
    }
  }
  if (!personal && d.login !== (found?.login || "proxy")) out.login = d.login;
  // Each list: new or changed entries, and the found ones the person took away.
  const diff = <F, T>(was: F[] | undefined, now: T[], key: (x: F | T) => string, entry: (x: T) => Record<string, unknown>, same: (f: F, t: T) => boolean, gone: (f: F) => Record<string, unknown>) => {
    const res: Record<string, unknown>[] = [];
    for (const t of now) {
      const f = was?.find((x) => key(x) === key(t));
      if (!f || !same(f, t)) res.push(entry(t));
    }
    for (const f of was ?? []) if (!now.some((t) => key(t) === key(f))) res.push({ ...gone(f), remove: true });
    return res;
  };
  type P = NonNullable<Setup["ports"]>[number];
  type H = NonNullable<Setup["hosts"]>[number];
  type V = NonNullable<Setup["storage"]>[number];
  type E = NonNullable<Setup["settings"]>[number];
  type C = NonNullable<Setup["secrets"]>[number];
  if (!personal) {
    const ports = diff<P, Draft["ports"][number]>(
      found?.ports,
      d.ports,
      (x) => `${x.port}/${x.protocol ?? "TCP"}`,
      (t) => ({ port: +t.port, protocol: t.protocol, ...(t.description ? { description: t.description } : {}) }),
      (f, t) => (f.description ?? "") === t.description,
      (f) => ({ port: f.port, protocol: f.protocol ?? "TCP" }),
    );
    if (ports.length) out.ports = ports as P[];
    const hosts = diff<H, Draft["hosts"][number]>(
      found?.hosts,
      d.hosts,
      (x) => x.subdomain,
      (t) => ({ subdomain: t.subdomain, kind: t.kind, ...(t.port ? { port: +t.port } : {}) }),
      (f, t) => (f.kind ?? "http") === t.kind && String(f.port || "") === t.port,
      (f) => ({ subdomain: f.subdomain }),
    );
    if (hosts.length) out.hosts = hosts as H[];
  }
  const storage = diff<V, Draft["storage"][number]>(
    found?.storage,
    d.storage,
    (x) => x.path,
    (t) => ({ path: t.path, size: `${Number(t.size)}Gi` }),
    (f, t) => gib(f.size) === String(Number(t.size)),
    (f) => ({ path: f.path }),
  );
  if (storage.length) out.storage = storage as V[];
  const settings = diff<E, Draft["settings"][number]>(
    found?.settings,
    d.settings,
    (x) => x.name,
    (t) => ({ name: t.name, value: t.value }),
    (f, t) => (f.value ?? "") === t.value,
    (f) => ({ name: f.name }),
  );
  if (settings.length) out.settings = settings as E[];
  const secrets = diff<C, Draft["secrets"][number]>(
    found?.secrets,
    d.secrets,
    (x) => x.name,
    (t) => ({ name: t.name, ...(t.description ? { description: t.description } : {}) }),
    (f, t) => (f.description ?? "") === t.description,
    (f) => ({ name: f.name }),
  );
  if (secrets.length) out.secrets = secrets as C[];
  return Object.keys(out).length ? out : undefined;
}

/** Settings from pasted KEY=value lines (an .env file); comments, blanks and export go. */
export function parseEnv(text: string): { name: string; value: string }[] {
  const out: { name: string; value: string }[] = [];
  for (const line of text.split(/\r?\n/)) {
    const m = /^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*?)\s*$/.exec(line);
    if (!m) continue;
    let value = m[2]!;
    if (/^(["']).*\1$/.test(value)) value = value.slice(1, -1);
    out.push({ name: m[1]!, value });
  }
  return out;
}

export type ReceiptLine = { icon: IconName; text: string; detail?: string; mark: "" | "+" | "-" };

/** What the app gets, line by line: what was found, + what the person adds, - what they take away. */
export function receipt(found: Setup | undefined, d: Draft, personal: boolean): ReceiptLine[] {
  const out: ReceiptLine[] = [];
  const login = personal ? "proxy" : d.login;
  out.push({ icon: "lock", text: { proxy: "Behind the cell's login", oidc: "Signs people in with cell accounts", none: "Open to anyone with the address" }[login], mark: login !== (found?.login || "proxy") ? "+" : "" });
  for (const b of BLOCKS) {
    const x = d.blocks[b.key];
    const was = !!found?.[b.key]?.use;
    if (personal && b.key === "models") continue;
    const engine = b.key === "database" ? ENGINES.find(([k]) => k === d.engine)?.[1] : "";
    const changed = b.key === "database" && d.engine !== (found?.database?.engine || "postgres");
    if (x.use) out.push({ icon: b.icon, text: engine ? `${b.title}, ${engine}` : b.title, detail: [x.env, b.keyEnv && x.keyEnv].filter(Boolean).join(", "), mark: was && !changed ? "" : "+" });
    else if (was) out.push({ icon: b.icon, text: b.title, mark: "-" });
  }
  const list = <F, T>(was: F[] | undefined, now: T[], key: (x: F | T) => string, line: (x: F | T) => Omit<ReceiptLine, "mark">) => {
    for (const t of now) if (key(t)) out.push({ ...line(t), mark: was?.some((f) => key(f) === key(t)) ? "" : "+" });
    for (const f of was ?? []) if (!now.some((t) => key(t) === key(f))) out.push({ ...line(f), mark: "-" });
  };
  if (!personal) {
    list(
      found?.ports,
      d.ports,
      (x) => (x.port ? `${x.port}/${x.protocol ?? "TCP"}` : ""),
      (x) => ({ icon: "globe", text: `Port ${x.port}/${x.protocol ?? "TCP"}`, detail: x.description || "an admin opens it" }),
    );
    list(
      found?.hosts,
      d.hosts,
      (x) => x.subdomain,
      (x) => ({ icon: "globe", text: `Name ${x.subdomain}`, detail: x.kind === "tcp" ? "a TLS stream" : "a web address" }),
    );
  }
  list(
    found?.storage,
    d.storage,
    (x) => x.path,
    // A found size has a unit (1Gi), a typed one is in GiB.
    (x) => ({ icon: "disk", text: x.path, detail: `${/[A-Za-z]/.test(x.size ?? "") ? gib(x.size) : x.size} GiB kept` }),
  );
  const names = (xs: { name: string }[]) => xs.map((x) => x.name).filter(Boolean);
  const sent = setupFrom(found, d, personal);
  const set = names(d.settings);
  if (set.length) out.push({ icon: "wrench", text: set.length === 1 ? "1 setting" : `${set.length} settings`, detail: set.join(", "), mark: sent?.settings ? "+" : "" });
  const sec = names(d.secrets);
  if (sec.length) out.push({ icon: "key", text: sec.length === 1 ? "1 secret you enter after the start" : `${sec.length} secrets you enter after the start`, detail: sec.join(", "), mark: sent?.secrets ? "+" : "" });
  return out;
}
