// Speaking to the ask box. The browser records; the speech model in the
// cell writes the recording down (E-162): what is said goes to no model
// provider and is not kept. The level of the same microphone feeds the fog
// around the box.
import { api, must } from "./api/client";

/** The browser can record the microphone. */
export const canSpeak = "mediaDevices" in navigator && "MediaRecorder" in globalThis;

export type Listening = { level: AnalyserNode; stop(): void; cancel(): void };

const why: Record<string, string> = {
  NotAllowedError: "The microphone is blocked for this page.",
  NotFoundError: "No microphone was found.",
  NotReadableError: "Another program holds the microphone.",
};

/** The longest recording; then it stops by itself. */
const LIMIT = 5 * 60_000;

/**
 * Records until stop (writes it down) or cancel (drops it). writing comes
 * when the recording goes to the speech model; end comes once, with what
 * was said or why it failed, and with neither after cancel. halt drops a
 * setup still waiting for the microphone.
 */
export async function listen(
  on: { writing(): void; end(said?: string, failure?: string): void },
  halt?: AbortSignal,
): Promise<Listening> {
  const stream = await navigator.mediaDevices
    .getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true } })
    .catch((err: unknown) => {
      const name = err instanceof DOMException ? err.name : "";
      throw new Error(why[name] ?? `The microphone does not start: ${err instanceof Error ? err.message : err}`);
    });
  if (halt?.aborted) {
    stream.getTracks().forEach((t) => t.stop());
    halt.throwIfAborted();
  }
  const audio = new AudioContext();
  const level = audio.createAnalyser();
  level.fftSize = 1024;
  level.smoothingTimeConstant = 0.55;
  audio.createMediaStreamSource(stream).connect(level);

  const rec = new MediaRecorder(stream);
  const parts: Blob[] = [];
  const upload = new AbortController();
  const limit = setTimeout(() => rec.state === "recording" && rec.stop(), LIMIT);
  let ended = false;
  const end = (said?: string, failure?: string) => {
    if (ended) return;
    ended = true;
    on.end(said, failure);
  };
  rec.ondataavailable = (e) => parts.push(e.data);
  rec.onstop = async () => {
    clearTimeout(limit);
    stream.getTracks().forEach((t) => t.stop());
    void audio.close();
    if (upload.signal.aborted) return end();
    on.writing();
    const recording = new Blob(parts, { type: rec.mimeType || "audio/webm" });
    try {
      const { text } = must(
        await api.POST("/v0/transcriptions", {
          body: recording,
          bodySerializer: (b) => b,
          headers: { "Content-Type": recording.type },
          signal: upload.signal,
        }),
      );
      end(text);
    } catch (err) {
      end(undefined, upload.signal.aborted ? undefined : `Speech input failed: ${err instanceof Error ? err.message : err}`);
    }
  };
  rec.start();
  return {
    level,
    stop: () => rec.state === "recording" && rec.stop(),
    cancel: () => {
      upload.abort();
      if (rec.state === "recording") rec.stop();
      else end();
    },
  };
}
