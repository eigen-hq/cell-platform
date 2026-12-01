// Unit checks of the backup target helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { checking, emptyForm, kindTitle, plainHttp, requestOf, shown, type TargetForm } from "../src/lib/backup.ts";

const form: TargetForm = {
  ...emptyForm(),
  region: "nbg1",
  endpoint: "https://ignored",
  otherRegion: "x",
  bucket: " bk ",
  accessKey: "AK",
  secretKey: "sk\n",
  prefix: "/a/b/",
  privateNetwork: true,
  // Other kinds' values stay out of the request.
  host: "ignored",
  user: "ignored",
  password: "ignored",
};

test("the form asks for Hetzner's endpoint of the region, or the one typed in", () => {
  assert.deepEqual(requestOf(form), { type: "s3", endpoint: "https://nbg1.your-objectstorage.com", region: "nbg1", bucket: "bk", accessKey: "AK", secretKey: "sk", prefix: "a/b" });
  const other = requestOf({ ...form, provider: "other", endpoint: " https://s3.test ", otherRegion: "", prefix: "" });
  assert.equal(other.endpoint, "https://s3.test");
  assert.equal(other.region, undefined);
  assert.equal(other.prefix, undefined);
  assert.equal(other.privateNetwork, undefined);
});

test("a Storage Box is its user's host on port 22, or 23 on request; a key replaces the password", () => {
  const box = { ...form, protocol: "sftp" as const, user: " u123456 ", password: " pw with spaces \n", prefix: "" };
  assert.deepEqual(requestOf(box), { type: "sftp", host: "u123456.your-storagebox.de", port: 22, user: "u123456", password: " pw with spaces ", prefix: undefined });
  const box23 = { ...box, boxPort: "23" as const };
  assert.equal(requestOf(box23).port, 23, "a box with SSH support on, its key in OpenSSH format");
  assert.equal(requestOf({ ...box23, server: "other" as const }).port, undefined, "the box's port stays the box's");
  assert.equal(requestOf({ ...box23, protocol: "smb" as const }).port, undefined);
  const server = { ...box, server: "other" as const, host: " nas.example.com ", port: "2222", auth: "key" as const, privateKey: "KEY\n" };
  assert.deepEqual(requestOf(server), { type: "sftp", host: "nas.example.com", port: 2222, user: "u123456", privateKey: "KEY", prefix: undefined });
  assert.equal(requestOf({ ...server, port: "" }).port, undefined);
});

test("WebDAV and SMB send their own values", () => {
  const dav = { ...form, protocol: "webdav" as const, url: " http://192.168.1.5/dav/ ", vendor: "other" as const, user: "b", password: "pw" };
  assert.deepEqual(requestOf(dav), { type: "webdav", endpoint: "http://192.168.1.5/dav/", vendor: "other", user: "b", password: "pw", prefix: "a/b", privateNetwork: true });
  const smb = { ...form, protocol: "smb" as const, host: "10.0.0.5", share: "/backups/", user: "b", password: "pw", domain: "" };
  assert.deepEqual(requestOf(smb), { type: "smb", host: "10.0.0.5", share: "backups", user: "b", password: "pw", domain: undefined, prefix: "a/b" });
});

test("a target's kind in plain words", () => {
  assert.equal(kindTitle({ configured: true, kind: "sftp", host: "u1.your-storagebox.de" }), "Hetzner Storage Box");
  assert.equal(kindTitle({ configured: true, kind: "sftp", host: "nas.example.com" }), "SFTP server");
  assert.equal(kindTitle({ configured: true }), "Target set");
});

test("plain http is asked for only for another service's http endpoint", () => {
  const http = { ...form, provider: "other" as const, endpoint: " http://10.0.0.5:9000" };
  assert.equal(plainHttp(http), true);
  assert.equal(requestOf(http).privateNetwork, true);
  assert.equal(requestOf({ ...http, privateNetwork: false }).privateNetwork, undefined);
  assert.equal(plainHttp(form), false);
  assert.equal(requestOf({ ...http, endpoint: "https://10.0.0.5" }).privateNetwork, undefined);
  assert.equal(plainHttp({ ...form, protocol: "sftp", endpoint: "http://10.0.0.5" }), false);
});

test("a poll from before the operator took up the check does not end it", () => {
  const check = (state: "checking" | "passed" | "failed", at: string) => ({ state, at, target: "t", by: "ann" });
  const asked = { configured: false, check: check("checking", "2026-11-25T10:00:00.500Z") };
  const old = { configured: true, check: check("passed", "2026-11-25T10:00:00.400Z") };
  assert.equal(checking(shown(old, asked)), true);
  assert.equal(shown(old, asked)!.configured, true);
  const failed = { configured: true, check: check("failed", "2026-11-25T10:00:09Z") };
  assert.equal(shown(failed, asked), failed);
  assert.equal(shown(null, asked), asked);
  assert.equal(shown(old, null), old);
});
