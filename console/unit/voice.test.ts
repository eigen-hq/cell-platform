// Stop during a pass that ends early: the last pass must still run.
import { test } from "node:test";
import assert from "node:assert/strict";

let now = 0;
Object.defineProperty(performance, "now", { value: () => now, configurable: true });
const decodes: Array<(samples: Float32Array) => void> = [];
let rec: FakeRecorder;
class FakeRecorder {
  state = "inactive";
  mimeType = "audio/webm";
  ondataavailable: ((e: { data: Blob }) => void) | null = null;
  onstop: (() => void) | null = null;
  onerror: (() => void) | null = null;
  constructor() {
    rec = this;
  }
  start() {
    this.state = "recording";
  }
  stop() {
    this.state = "inactive";
    this.ondataavailable?.({ data: new Blob(["z"]) });
    this.onstop?.();
  }
}
Object.defineProperty(globalThis, "navigator", {
  value: { mediaDevices: { getUserMedia: async () => ({ getTracks: () => [] }) } },
  configurable: true,
});
Object.assign(globalThis, {
  location: { origin: "http://cell.test", pathname: "/", search: "" },
  MediaRecorder: FakeRecorder,
  AudioContext: class {
    resume = async () => {};
    close = async () => {};
    createAnalyser = () => ({});
    createMediaStreamSource = () => ({ connect() {} });
  },
  OfflineAudioContext: class {
    decodeAudioData = () => new Promise((r) => decodes.push((s: Float32Array) => r({ getChannelData: () => s })));
  },
});
const { listen } = await import("../src/lib/voice.ts");
const tick = () => new Promise((r) => setTimeout(r, 0));

test("stop during a pass that ends early still writes down the end", async () => {
  let ended = false;
  const mic = await listen({ heard() {}, writing() {}, end: () => (ended = true) });
  now = 5000; // past the first two seconds
  rec.ondataavailable!({ data: new Blob(["a"]) }); // a pass begins and decodes
  await tick();
  assert.equal(decodes.length, 1);
  mic.stop(); // the last part and onstop come while the pass is busy
  decodes[0]!(new Float32Array(100)); // too short to be ready: the pass returns early
  for (let i = 0; i < 5; i++) {
    await tick();
    decodes.slice(1).forEach((d) => d(new Float32Array(100)));
  }
  assert.ok(ended, "the final pass ran and ended the dictation");
});

test("a pass that ends early does not start the next before its time", async () => {
  decodes.length = 0;
  now = 0;
  const mic = await listen({ heard() {}, writing() {}, end() {} });
  now = 5000;
  rec.ondataavailable!({ data: new Blob(["a"]) });
  await tick();
  decodes[0]!(new Float32Array(100));
  for (let i = 0; i < 5; i++) await tick();
  assert.equal(decodes.length, 1, "no second pass within the step");
  now = 6100;
  rec.ondataavailable!({ data: new Blob(["b"]) });
  await tick();
  assert.equal(decodes.length, 2);
  mic.cancel();
});
