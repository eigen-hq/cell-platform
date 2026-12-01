// The mock refuses an account without a console role what the API refuses it (E-147).
import { test } from "node:test";
import assert from "node:assert/strict";

process.env.MOCK_ROLE = "none";
const { answer, mock, Refused } = await import("../mock/server.ts");
const { cell } = await import("../mock/data.ts");

test("a person without a role shares knowledge and sees nothing else", () => {
  const c = cell(Date.now(), "localhost");
  const get = (path: string) => answer(c, "GET", path, new URLSearchParams(), {});
  assert.ok(Array.isArray(get("/v0/context")));
  for (const path of ["/v0/apps", "/v0/users"]) assert.throws(() => get(path), (e: unknown) => e instanceof Refused && e.status === 403);
});

test("the event stream refuses a person without a role", async () => {
  type Handler = (req: unknown, res: unknown, next: () => void) => Promise<void>;
  let handle: Handler | undefined;
  const hook = mock().configureServer as (server: unknown) => void;
  hook({ middlewares: { use: (h: Handler) => (handle = h) }, config: { logger: { error() {} } } });
  let status = 0;
  const res = { writeHead: (s: number) => (status = s), write() {}, end() {} };
  // Closed at the end, so a stream opened by mistake stops its heartbeat.
  const closers: (() => void)[] = [];
  const req = { url: "/v0/events", headers: {}, method: "GET", on: (_: string, close: () => void) => closers.push(close) };
  try {
    await handle!(req, res, () => {});
    assert.equal(status, 403);
  } finally {
    for (const close of closers) close();
  }
});
