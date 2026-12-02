// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { again, fileKind, given, linkKind, madeBy, missing, startable, takesCredentials, uploadProblem, type Deploy } from "../src/lib/deploy.ts";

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
