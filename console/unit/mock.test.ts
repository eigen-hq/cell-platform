// The mock keeps the API's reader rules for shared knowledge (E-147).
import { mock, test } from "node:test";
import assert from "node:assert/strict";
import { Readable } from "node:stream";

process.env.MOCK_ROLE = "viewer";
const { answer, json, rawPath, Refused } = await import("../mock/server.ts");
const { cell } = await import("../mock/data.ts");

test("a person opens only the entries their search shows", () => {
  const c = cell(Date.now(), "localhost");
  const get = (path: string) => answer(c, "GET", path, new URLSearchParams(), {});
  const shown = (get("/v0/context") as { id: string }[]).map((e) => e.id);
  assert.ok(shown.length > 0 && shown.length < c.context.length);
  const search = (query: string) => answer(c, "GET", "/v0/context", new URLSearchParams(query), {}) as unknown[];
  assert.deepEqual([search("limit=1").length, search("limit=%2B2").length, search("limit=").length], [1, 2, shown.length]);
  for (const bad of ["limit=21", "limit=-1", "limit=0", "limit=x", `q=${"a".repeat(501)}`, "app=Not An App"])
    assert.throws(() => search(bad), (e: unknown) => e instanceof Refused && e.status === 400);
  for (const { id } of c.context) {
    if (shown.includes(id)) assert.equal((get(`/v0/context/${id}`) as { id: string }).id, id);
    else assert.throws(() => get(`/v0/context/${id}`), (e: unknown) => e instanceof Refused && e.status === 404);
  }
});

// Before any other write: the mock has given no id yet.
test("a new entry never takes the id of a deleted one", () => {
  const c = cell(Date.now(), "localhost");
  const top = String(Math.max(...c.context.map((e) => +e.id)));
  c.context.find((e) => e.id === top)!.owner = "paul";
  answer(c, "DELETE", `/v0/context/${top}`, new URLSearchParams(), {});
  assert.notEqual((answer(c, "POST", "/v0/context", new URLSearchParams(), { title: "x", body: "x", readers: [] }) as { id: string }).id, top);
});

test("a change replaces what the person writes and keeps what the platform keeps", () => {
  const c = cell(Date.now(), "localhost");
  const write = (method: string, path: string, body: Record<string, unknown>) => answer(c, method, path, new URLSearchParams(), body) as Record<string, unknown>;
  const made = write("POST", "/v0/context", { title: "VPN", ref: "https://wiki.test/vpn", readers: ["*"] });
  assert.deepEqual([made.owner, made.mine], ["paul", true]);
  // A change names the version it starts from: the last one it read.
  let version = made.updatedAt;
  const put = (body: Record<string, unknown>) => {
    const out = write("PUT", `/v0/context/${made.id}`, { updatedAt: version, ...body });
    version = out.updatedAt;
    return out;
  };
  const refused = (status: number, body: Record<string, unknown>) =>
    assert.throws(() => write("PUT", `/v0/context/${made.id}`, { updatedAt: version, ...body }), (e: unknown) => e instanceof Refused && e.status === status);
  refused(400, { title: "VPN", body: "x", readers: [], updatedAt: undefined });
  refused(409, { title: "VPN", body: "x", readers: [], updatedAt: "2000-01-01T00:00:00.000Z" });
  assert.throws(() => write("POST", "/v0/context", { title: "x", body: "x", readers: [], updatedAt: version }), (e: unknown) => e instanceof Refused && e.status === 400);
  const changed = put({ title: "VPN", body: "Text.", readers: null });
  assert.deepEqual([changed.id, changed.owner, changed.ref, changed.body, changed.createdAt], [made.id, "paul", undefined, "Text.", made.createdAt]);
  for (const bad of [{}, { ref: "javascript:alert(1)" }, { ref: "https://[broken" }, { ref: "https:example.com" }, { ref: "https://example.com/%zz" }, { ref: "https:///example.com" }, { ref: "https://example.com/#a?%zz" }, { ref: "https://example.com/a%#12" }, { ref: "https://\\example.com" }, { ref: "https://example.com/a\tb" }, { ref: "https://ex%41mple.com/" }, { ref: "https://a[b@example.com/" }, { body: "a".repeat(19999) + "\0" }, { body: "x", readers: ["user:"] }, { body: "x", readers: "*" }, { body: 1 }, { body: "x", owner: "eve" }])
    refused(400, { title: "VPN", readers: [], ...bad });
  assert.deepEqual(put({ title: "VPN", body: "x", readers: ["group:b", "*", "group:b"] }).readers, ["*", "group:b"]);
  // A person added by username is kept by account id, also once the name goes to another account.
  const shared = put({ title: "VPN", body: "x", readers: ["user:anna", "group:b"] });
  assert.deepEqual([shared.readers, shared.names], [["group:b", "user:id-anna"], { "user:id-anna": "anna" }]);
  assert.deepEqual(put({ title: "VPN", body: "x", readers: shared.readers }).readers, ["group:b", "user:id-anna"]);
  refused(400, { title: "VPN", body: "x", readers: ["user:ghost"] });
  // A group name counts characters, not UTF-16 units.
  const group = (n: number) => `group:${"\u{1F600}".repeat(n)}`;
  assert.deepEqual(put({ title: "VPN", body: "x", readers: [group(150)] }).readers, [group(150)]);
  refused(400, { title: "VPN", body: "x", readers: [group(151)] });
  assert.equal(put({ title: "VPN", body: "a".repeat(19997) + "\0", ref: "https://[fe80::1%25en0]/a?%zz#x\ty" }).body, "a".repeat(19997) + "\uFFFD");
  write("DELETE", `/v0/context/${made.id}`, {});
  assert.notEqual(write("POST", "/v0/context", { title: "Next", body: "x", readers: [] }).id, made.id);
});

test("a change moves the version on while the clock stands still", () => {
  mock.timers.enable({ apis: ["Date"], now: Date.parse("2030-01-01T00:00:00.000Z") });
  try {
    const c = cell(Date.now(), "localhost");
    const write = (body: Record<string, unknown>) => answer(c, "PUT", `/v0/context/${made.id}`, new URLSearchParams(), { title: "x", body: "x", readers: [], ...body }) as { updatedAt: string };
    const made = answer(c, "POST", "/v0/context", new URLSearchParams(), { title: "x", body: "x", readers: [] }) as { id: string; updatedAt: string };
    const first = write({ updatedAt: made.updatedAt });
    assert.notEqual(first.updatedAt, made.updatedAt);
    assert.notEqual(write({ updatedAt: first.updatedAt }).updatedAt, first.updatedAt);
    assert.throws(() => write({ updatedAt: first.updatedAt }), (e: unknown) => e instanceof Refused && e.status === 409);
    // The same instant in another zone is the same version; what is no instant is refused.
    const last = (answer(c, "GET", `/v0/context/${made.id}`, new URLSearchParams(), {}) as { updatedAt: string }).updatedAt;
    for (const bad of ["yesterday", "2030-13-01T00:00:00Z", "2030-02-30T00:00:00Z", "2030-01-01T24:00:00Z", "2030-01-01T00:00:00+24:00", "2030-01-01", "0001-01-01T00:00:00Z", "0001-01-01T01:00:00+01:00", 1, null])
      assert.throws(() => write({ updatedAt: bad }), (e: unknown) => e instanceof Refused && e.status === 400);
    // 100 microseconds, a nanosecond or a tenth of one later is another version, and changes nothing.
    for (const later of ["100Z", "000001Z", "0000001Z"])
      assert.throws(() => write({ updatedAt: last.replace("Z", later) }), (e: unknown) => e instanceof Refused && e.status === 409);
    assert.equal((answer(c, "GET", `/v0/context/${made.id}`, new URLSearchParams(), {}) as { updatedAt: string }).updatedAt, last);
    assert.notEqual(write({ updatedAt: last.replace("Z", "+00:00") }).updatedAt, last);
  } finally {
    mock.timers.reset();
  }
});

test("a body read in pieces keeps its characters", async () => {
  const raw = Buffer.from(JSON.stringify({ title: "Caf\u00e9" }));
  // The second piece arrives after the first is read, ending inside the \u00e9.
  const pieces = async function* () {
    yield raw.subarray(0, raw.length - 3);
    await new Promise((r) => setImmediate(r));
    yield raw.subarray(raw.length - 3);
  };
  const req = Readable.from(pieces(), { objectMode: false });
  assert.deepEqual(await json(req as never), { title: "Caf\u00e9" });
});

test("a path the API has no route for changes nothing", () => {
  const c = cell(Date.now(), "localhost");
  const made = answer(c, "POST", "/v0/context", new URLSearchParams(), { title: "x", body: "x", readers: [] }) as { id: string };
  for (const url of [`/v0/context/${made.id}/`, `/v0/context//${made.id}`, `/v0/context/${made.id}/x/y`, `/v0/context/%2e/${made.id}?x=1`, `/v0/x/../context/${made.id}`])
    assert.throws(() => answer(c, "DELETE", rawPath(url), new URLSearchParams(), {}));
  assert.equal((answer(c, "GET", `/v0/context/${made.id}`, new URLSearchParams(), {}) as { id: string }).id, made.id);
});
