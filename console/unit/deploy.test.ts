// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { again, draftOf, draftProblems, fileKind, given, linkKind, madeBy, missing, parseEnv, receipt, secretName, setupFrom, startable, takesCredentials, uploadProblem, type Deploy, type Setup } from "../src/lib/deploy.ts";

const deploy = (more: Partial<Deploy>): Deploy => ({
  name: "d",
  input: { kind: "git", url: "https://example.org/team/wiki", ref: "main" },
  requester: { kind: "Human", name: "anna" },
  cancelled: false,
  revision: 0,
  stage: "Understood",
  summary: "",
  manifest: null,
  history: [],
  createdAt: "2026-12-01T10:00:00Z",
  credentials: [],
  ...more,
});
const start = { by: "anna", at: "2026-12-01T10:01:00Z", name: "wiki", mode: "company" as const };

test("a deploy is started once, then takes credentials until it is cancelled", () => {
  assert.equal(startable(deploy({})), true);
  assert.equal(startable(deploy({ start })), false);
  const creds = [{ name: "API_KEY", set: false }, { name: "TOKEN", set: true }];
  assert.equal(takesCredentials(deploy({ credentials: creds })), false, "not started: the API answers 409");
  assert.equal(takesCredentials(deploy({ start, credentials: creds })), true);
  assert.equal(takesCredentials(deploy({ start, credentials: creds, cancelled: true })), false);
  assert.deepEqual(missing(deploy({ credentials: creds })).map((c) => c.name), ["API_KEY"]);
});

test("each kind runs again its own way, only once it ended", () => {
  assert.equal(again(deploy({ stage: "Build" })), "none");
  assert.equal(again(deploy({ stage: "Ready" })), "read");
  assert.equal(again(deploy({ stage: "Failed", input: { kind: "upload", file: "web.zip" } })), "files");
  assert.equal(again(deploy({ stage: "Ready", input: { kind: "compose", text: "services: {}" } })), "text");
  assert.equal(again(deploy({ stage: "Ready", input: { kind: "catalog", catalog: "memos" } })), "none");
});

test("the box tells a repository from an image, and an app finds its newest deploy", () => {
  assert.equal(linkKind(" https://example.org/team/wiki "), "git");
  assert.equal(linkKind("ghcr.io/team/wiki:1.2"), "image");
  assert.equal(given(deploy({})), "example.org/team/wiki @ main");
  const list = [deploy({ name: "new", app: "wiki", appUID: "u2" }), deploy({ name: "old", app: "wiki", appUID: "u1" })];
  assert.equal(madeBy(list, "u2")?.name, "new");
  assert.equal(madeBy(list, "u3"), undefined, "a later app of the name has no source");
  const failed = deploy({ name: "failed", stage: "Failed", start: { ...start, appUID: "u2", follows: "new" } });
  assert.equal(madeBy([failed, ...list], "u2")?.name, "failed", "a run again that failed before it changed the app");
});

test("the box takes archives up to 100 MB and tells a manifest from a Compose file", () => {
  assert.equal(uploadProblem({ name: "web.tar.gz", size: 1024 }), "");
  assert.match(uploadProblem({ name: "web.rar", size: 1024 }), /no \.zip/);
  assert.match(uploadProblem({ name: "web.zip", size: 101 * 1024 ** 2 }), /100 MB/);
  assert.equal(fileKind("apiVersion: cell.internal/v1alpha1\nkind: App\nmetadata:\n  name: wiki\n"), "manifest");
  assert.equal(fileKind("services:\n  wiki:\n    image: wiki:1\n"), "compose");
  assert.equal(fileKind('kind: "App" # the wiki\nmetadata:\n  name: wiki\n'), "manifest");
  assert.equal(fileKind('{"apiVersion":"cell.internal/v1alpha1","kind":"App","spec":{}}'), "manifest");
  assert.equal(fileKind("  apiVersion: cell.internal/v1alpha1\n  kind: App\n  metadata:\n    name: whoami\n"), "manifest");
  assert.equal(fileKind("'kind': App\nspec: {}\n"), "manifest");
  assert.equal(fileKind("kind : App\nspec: {}\n"), "manifest");
  assert.equal(fileKind("apiVersion: cell.internal/v1alpha1\nkind: Ap\n"), "manifest");
  assert.equal(fileKind("services:\n  web:\n    labels:\n      kind: Application\n"), "compose");
  assert.equal(fileKind("services:\n  web:\n    labels:\n      kind: App\n"), "compose");
  assert.equal(fileKind('{"services":{"web":{"image":"nginx"}}}'), "compose");
  assert.equal(fileKind("--- {services: {web: {image: nginx}}}\n"), "compose");
  assert.equal(fileKind("---\nservices:\n  web:\n    image: nginx\n"), "compose");
  assert.equal(fileKind("--- {kind: App, spec: {}}\n"), "manifest");
  assert.equal(fileKind("image: ghcr.io/team/wiki:2\naccess:\n  port: 80\n"), "manifest");
  assert.equal(fileKind('{"kind":"App","spec":{"config":{"services":{"db":1}}}}'), "manifest");
  assert.equal(fileKind("kind: App\nspec:\n  values:\n    services:\n      db: {}\n"), "manifest");
  assert.equal(fileKind("# app\n  services:\n    web:\n      image: nginx\n"), "compose");
  assert.equal(fileKind("  kind: App\n  spec:\n    services:\n      db: {}\n"), "manifest");
  assert.equal(fileKind("# app\n{version: '3', services: {web: {image: nginx}}}\n"), "compose");
  assert.equal(fileKind("{kind: App, spec: {services: {db: {}}}}"), "manifest");
});

test("the setup sends only what the person changed against what was found (E-255)", () => {
  const found: Setup = { database: { use: true }, cache: { use: false }, turn: { use: false }, models: { use: false }, login: "proxy", ports: [{ port: 7882, protocol: "UDP", description: "media" }], storage: [{ path: "/data", size: "5Gi" }], settings: [{ name: "TZ", value: "UTC" }] };
  const d = draftOf(found);
  assert.equal(setupFrom(found, d, false), undefined, "untouched: nothing to send");
  assert.equal(d.storage[0]!.size, "5");
  d.blocks.database.use = false;
  d.blocks.turn.use = true;
  d.blocks.turn.keyEnv = "CALL_TURN_SECRET";
  d.login = "oidc";
  d.ports = [];
  d.settings.push({ name: "LOG", value: "debug" });
  d.secrets.push({ name: "SMTP_PASSWORD", description: "" });
  assert.deepEqual(setupFrom(found, d, false), {
    database: { use: false },
    turn: { use: true, keyEnv: "CALL_TURN_SECRET" },
    login: "oidc",
    ports: [{ port: 7882, protocol: "UDP", remove: true }],
    settings: [{ name: "LOG", value: "debug" }],
    secrets: [{ name: "SMTP_PASSWORD" }],
  });
  // Just for me: no ports, names, models or sign-in of its own.
  d.blocks.models.use = true;
  const own = setupFrom(found, d, true)!;
  assert.equal(own.models, undefined);
  assert.equal(own.login, undefined);
  assert.equal(own.ports, undefined);
  // Without a found manifest a block left off is not chosen.
  const fresh = draftOf();
  fresh.blocks.cache.use = true;
  assert.deepEqual(setupFrom(undefined, fresh, false), { cache: { use: true } });
  const lines = receipt(found, d, false).map((l) => `${l.mark}${l.text}`);
  assert.ok(lines.includes("-Database") && lines.includes("+Calls") && lines.includes("-Port 7882/UDP") && lines.includes("/data"), lines.join("; "));
});

test("a draft with a bad name or a twice listed entry cannot go", () => {
  const d = draftOf();
  assert.deepEqual(draftProblems(d, false), []);
  d.settings = [{ name: "1X", value: "" }];
  d.ports = [{ port: "70000", protocol: "TCP", description: "" }];
  assert.equal(draftProblems(d, false).length, 2);
  assert.equal(draftProblems(d, true).length, 1, "a personal app sends no ports");
});

test("a pasted .env file becomes settings", () => {
  assert.deepEqual(parseEnv('# comment\nexport TZ="UTC"\n\nLOG_LEVEL = debug\nnot a line\nURL=https://a.b/?x=1\n'), [
    { name: "TZ", value: "UTC" },
    { name: "LOG_LEVEL", value: "debug" },
    { name: "URL", value: "https://a.b/?x=1" },
  ]);
});

test("a setting named like a secret goes as a secret, by the API's rule (E-257)", () => {
  for (const n of ["SMTP_PASSWORD", "DB_PASS", "smtpPass", "API_KEY", "GITHUB_TOKEN", "JWT_SECRET"]) assert.equal(secretName(n), true, n);
  for (const n of ["TZ", "PASSAGE", "LOG_LEVEL", "DATABASE_URL", "KEYBOARD"]) assert.equal(secretName(n), false, n);
  const d = draftOf();
  d.settings = [{ name: "SMTP_PASSWORD", value: "x" }];
  assert.match(draftProblems(d, false).join(" "), /SMTP_PASSWORD looks like a secret/);
});
