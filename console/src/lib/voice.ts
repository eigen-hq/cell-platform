// Speaking to the ask box. The browser records the microphone as for any
// recording; the speech model in the cell writes it down (E-162): what is
// said goes to no model provider and is not kept. The words show up while
// the person speaks (E-167): the recording is written down again and again
// while it grows, and a sentence written the same twice is done. The level
// of the same microphone feeds the fog around the box.
import { api, must } from "./api/client";
import { Agreement, RATE, wav } from "./dictation";

/** The browser can hear the microphone. */
export const canSpeak = "mediaDevices" in navigator && "MediaRecorder" in globalThis;

export type Listening = { level: AnalyserNode; stop(): void; cancel(): void; adopt(): void };

const why: Record<string, string> = {
  NotAllowedError: "The microphone is blocked for this page. Allow it in the browser's settings for this site, then tap the microphone again; Safari also asks again after a reload.",
  NotFoundError: "No microphone was found.",
  NotReadableError: "Another program holds the microphone.",
};

/** The longest dictation; then it stops by itself. */
const LIMIT = 5 * 60_000;
/** The recorder hands over what it has this often, in milliseconds. */
const SLICE = 250;
/** Milliseconds from one pass to the next, at the least. */
const STEP = 1000;
/** Speech shorter than this is not worth writing down. */
const CRUMB = RATE / 4;

/** The recording so far as samples at the speech model's rate. */
async function decode(recording: Blob): Promise<Float32Array> {
  // ponytail: reads the whole recording on every pass; cheap for five minutes.
  const audio = await new OfflineAudioContext(1, 1, RATE).decodeAudioData(await recording.arrayBuffer());
  return audio.getChannelData(0);
}

const transcribe = async (body: Blob, signal: AbortSignal) =>
  must(await api.POST("/v0/transcriptions", { body, bodySerializer: (b) => b, headers: { "Content-Type": body.type }, signal }));

/**
 * Listens until stop or cancel. heard comes whenever the words change: done
 * stays as it is, growing may still change. writing comes on stop, while
 * the last words are written down; end comes once, with why it failed if it
 * did, and with nothing after cancel. adopt drops what is still growing:
 * the person edited it. halt drops a setup still waiting for the
 * microphone.
 */
export async function listen(
  on: { heard(done: string, growing: string): void; writing(): void; end(failure?: string): void },
  halt?: AbortSignal,
): Promise<Listening> {
  const stream = await navigator.mediaDevices
    .getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true } })
    .catch((err: unknown) => {
      const name = err instanceof DOMException ? err.name : "";
      throw new Error(why[name] ?? `The microphone does not start: ${err instanceof Error ? err.message : err}`);
    });
  // Made once the microphone runs: made before, Safari hears it faintly
  // (WebKit 218012). It only measures the level; the recorder records.
  const audio = new AudioContext();
  void audio.resume();
  let released = false;
  const release = () => {
    if (released) return;
    released = true;
    stream.getTracks().forEach((t) => t.stop());
    void audio.close();
  };
  let rec: MediaRecorder;
  try {
    halt?.throwIfAborted();
    rec = new MediaRecorder(stream);
  } catch (err) {
    release();
    throw err;
  }
  const level = audio.createAnalyser();
  level.fftSize = 1024;
  level.smoothingTimeConstant = 0.55;
  audio.createMediaStreamSource(stream).connect(level);

  const type = rec.mimeType || "audio/webm";
  const parts: Blob[] = [];
  const agree = new Agreement();
  const upload = new AbortController();
  let busy = false; // one pass at a time
  let due = performance.now() + 2 * STEP; // the first pass needs two seconds of speech
  let stopped = false; // the person stopped
  let recorded = false; // the recorder handed over its last part
  let ended = false;
  let read = false; // the browser read its recording back once
  let taken = false; // the person took the words still growing
  let round = 0; // counts takes: a pass begun before one is dropped
  const finish = (failure?: string) => {
    if (ended) return;
    ended = true;
    clearTimeout(limit);
    if (rec.state !== "inactive") rec.stop();
    release();
    upload.abort();
    on.end(failure);
  };
  // The window of the recording not yet done goes to the model; once the
  // recorder stopped, one last time for everything.
  const pump = async () => {
    if (busy || ended || (!recorded && performance.now() < due)) return;
    busy = true;
    due = performance.now() + STEP;
    const final = recorded;
    const turn = round;
    try {
      const recording = new Blob(parts, { type });
      const samples = await decode(recording).catch((err: unknown) => {
        if (final && read) throw err;
        return null; // a part may end mid-frame: the next pass reads it
      });
      if (!samples) {
        // This browser cannot read its recording back: the words come at
        // the end, all at once, as before live dictation (E-162).
        if (final) {
          on.heard((await transcribe(recording, upload.signal)).text, "");
          finish();
        }
        return;
      }
      read = true;
      if (taken) {
        agree.drop(samples.length);
        taken = false;
      }
      if (!final && !agree.ready(samples.length)) return;
      const open = samples.subarray(agree.from);
      const { segments } = open.length < CRUMB ? { segments: [] } : await transcribe(wav([open]), upload.signal);
      if (turn === round) {
        const { done, growing } = agree.pass(segments, samples.length, final);
        on.heard(done, growing);
        if (final) return finish();
      }
    } catch (err) {
      return finish(upload.signal.aborted ? undefined : `Speech input failed: ${err instanceof Error ? err.message : err}`);
    } finally {
      busy = false;
    }
    void pump();
  };
  const stop = () => {
    if (stopped || ended) return;
    stopped = true;
    clearTimeout(limit);
    rec.stop(); // the last part comes, then onstop
    on.writing();
  };
  const limit = setTimeout(stop, LIMIT);
  rec.ondataavailable = (e) => {
    if (e.data.size) parts.push(e.data);
    void pump();
  };
  rec.onstop = () => {
    recorded = true;
    release();
    void pump();
  };
  rec.onerror = () => finish("The recording failed.");
  try {
    rec.start(SLICE);
  } catch (err) {
    ended = true;
    clearTimeout(limit);
    release();
    throw err;
  }
  return {
    level,
    stop,
    cancel: () => finish(),
    adopt: () => {
      taken = true;
      round++;
    },
  };
}
