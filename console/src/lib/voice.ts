// Speaking to the ask box. The browser hears the microphone; the speech
// model in the cell writes it down (E-162): what is said goes to no model
// provider and is not kept. The words show up while the person speaks
// (E-166): what is said is cut into pieces at pauses, and the piece still
// growing is written down again and again. The level of the same
// microphone feeds the fog around the box.
import { api, must } from "./api/client";
import { Cutter, RATE, down, wav, type Piece } from "./dictation";

/** The browser can hear the microphone. */
export const canSpeak = "mediaDevices" in navigator && "AudioWorkletNode" in globalThis;

export type Listening = { level: AnalyserNode; stop(): void; cancel(): void; adopt(): void };

const why: Record<string, string> = {
  NotAllowedError: "The microphone is blocked for this page.",
  NotFoundError: "No microphone was found.",
  NotReadableError: "Another program holds the microphone.",
};

/** The longest dictation; then it stops by itself. */
const LIMIT = 5 * 60_000;
/** New speech in the growing piece before it is written down again. */
const STEP = 0.5 * RATE;

const said = (pieces: Piece[]) =>
  pieces
    .map((p) => p.text)
    .filter(Boolean)
    .join(" ");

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
  // Made and started in the click, so Safari lets it run.
  const audio = new AudioContext();
  void audio.resume();
  let stream: MediaStream | undefined;
  const release = () => {
    stream?.getTracks().forEach((t) => t.stop());
    void audio.close();
  };
  try {
    await audio.audioWorklet.addModule("/pcm.js");
    stream = await navigator.mediaDevices
      .getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true } })
      .catch((err: unknown) => {
        const name = err instanceof DOMException ? err.name : "";
        throw new Error(why[name] ?? `The microphone does not start: ${err instanceof Error ? err.message : err}`);
      });
    halt?.throwIfAborted();
  } catch (err) {
    release();
    throw err;
  }
  const source = audio.createMediaStreamSource(stream);
  const level = audio.createAnalyser();
  level.fftSize = 1024;
  level.smoothingTimeConstant = 0.55;
  source.connect(level);
  // Silent: it writes nothing out, but only a node that plays runs.
  const pcm = new AudioWorkletNode(audio, "pcm");
  source.connect(pcm).connect(audio.destination);

  const cutter = new Cutter();
  const upload = new AbortController();
  let busy = false; // one piece goes to the model at a time
  let stopped = false; // the microphone is off
  let ended = false;
  const finish = (failure?: string) => {
    if (ended) return;
    ended = true;
    clearTimeout(limit);
    if (!stopped) {
      stopped = true;
      release();
    }
    upload.abort();
    on.end(failure);
  };
  // Pieces written down for good leave the cutter as done text.
  const hear = () => {
    const k = cutter.pieces.findIndex((p) => !p.final);
    on.heard(said(cutter.pieces.splice(0, k)), said(cutter.pieces));
  };
  // The oldest piece first: a closed one for its last words, the growing
  // one once it has new speech. Speech that comes meanwhile waits.
  const pump = async () => {
    if (busy || ended) return;
    const p = cutter.pieces.find((p) => p.voiced && !p.final && (p.closed || p.length - p.heard >= STEP));
    if (!p) {
      if (stopped && !cutter.pieces.some((p) => p.voiced && !p.final)) finish();
      return;
    }
    busy = true;
    const length = p.length;
    try {
      const { text } = must(
        await api.POST("/v0/transcriptions", {
          body: wav(p.parts),
          bodySerializer: (b) => b,
          headers: { "Content-Type": "audio/wav" },
          signal: upload.signal,
        }),
      );
      p.text = text.trim();
      p.heard = length;
      // A cut may have moved its end to the next piece meanwhile.
      p.final = p.closed && p.length === length;
    } catch (err) {
      return finish(upload.signal.aborted ? undefined : `Speech input failed: ${err instanceof Error ? err.message : err}`);
    } finally {
      busy = false;
    }
    if (ended) return;
    hear();
    void pump();
  };
  pcm.port.onmessage = (e: MessageEvent<Float32Array>) => {
    if (stopped) return;
    cutter.push(down(e.data, audio.sampleRate));
    void pump();
  };
  const stop = () => {
    if (stopped) return;
    stopped = true;
    clearTimeout(limit);
    release();
    cutter.end();
    on.writing();
    void pump();
  };
  const limit = setTimeout(stop, LIMIT);
  return {
    level,
    stop,
    cancel: () => finish(),
    adopt: () => {
      cutter.reset();
      void pump();
    },
  };
}
