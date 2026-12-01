// Speaking to the ask box. Speech becomes text on this device only
// (processLocally): what is said never goes to a speech service. A browser
// without on-device recognition gets no mic button. The level of the same
// microphone feeds the fog around the box.

type Said = { isFinal: boolean; 0: { transcript: string } };
type Recognizer = {
  lang: string;
  continuous: boolean;
  interimResults: boolean;
  processLocally: boolean;
  onresult: ((e: { results: ArrayLike<Said> }) => void) | null;
  onerror: ((e: { error: string }) => void) | null;
  onend: (() => void) | null;
  start(track?: MediaStreamTrack): void;
  stop(): void;
  abort(): void;
};
type Options = { langs: string[]; processLocally: boolean };
type RecognizerClass = {
  new (): Recognizer;
  available?(o: Options): Promise<"unavailable" | "downloadable" | "downloading" | "available">;
  install?(o: Options): Promise<boolean>;
};

const Speech = (globalThis as { SpeechRecognition?: RecognizerClass; webkitSpeechRecognition?: RecognizerClass }).SpeechRecognition ??
  (globalThis as { webkitSpeechRecognition?: RecognizerClass }).webkitSpeechRecognition;

/** The browser can turn speech into text without sending it anywhere. */
export const canSpeak = !!(Speech?.available && Speech.install && navigator.mediaDevices?.getUserMedia);

export type Listening = { level: AnalyserNode; stop(): void; cancel(): void };

const why: Record<string, string> = {
  "not-allowed": "The microphone is blocked for this page.",
  "audio-capture": "No microphone was found.",
  "language-not-supported": "This browser cannot understand this language on this device.",
  "service-not-allowed": "This browser does not allow speech input here.",
};

/**
 * Listens until stop (keeps what was said) or cancel (drops the rest).
 * text gets everything said so far; end gets a reason when it failed.
 * halt drops a setup still waiting for a model or the microphone.
 */
export async function listen(
  lang: string,
  on: { preparing(): void; text(said: string): void; end(failure?: string): void },
  halt?: AbortSignal,
): Promise<Listening> {
  if (!Speech?.available || !Speech.install) throw new Error("This browser cannot turn speech into text on this device.");
  const options = { langs: [lang], processLocally: true };
  const state = await Speech.available(options);
  halt?.throwIfAborted();
  if (state === "unavailable") throw new Error(`This browser cannot turn ${lang} speech into text on this device.`);
  if (state !== "available") {
    on.preparing();
    if (!(await Speech.install(options))) throw new Error(`The speech model for ${lang} could not be installed.`);
    halt?.throwIfAborted();
  }

  const stream = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true } });
  if (halt?.aborted) {
    stream.getTracks().forEach((t) => t.stop());
    halt.throwIfAborted();
  }
  const audio = new AudioContext();
  const level = audio.createAnalyser();
  level.fftSize = 1024;
  level.smoothingTimeConstant = 0.55;
  audio.createMediaStreamSource(stream).connect(level);

  const release = () => {
    stream.getTracks().forEach((t) => t.stop());
    void audio.close();
  };
  let failure: string | undefined;
  let closed = false;
  const close = () => {
    if (closed) return;
    closed = true;
    release();
    on.end(failure);
  };

  const rec = new Speech();
  rec.lang = lang;
  rec.processLocally = true;
  rec.continuous = true;
  rec.interimResults = true;
  rec.onresult = (e) => on.text(Array.from(e.results, (r) => r[0].transcript).join("").trim());
  rec.onerror = (e) => {
    if (e.error !== "aborted" && e.error !== "no-speech") failure = why[e.error] ?? `Speech input stopped: ${e.error}.`;
  };
  rec.onend = close;
  try {
    // Browsers that take a track listen to the same microphone; others
    // ignore it and open their own.
    rec.start(stream.getAudioTracks()[0]);
  } catch (err) {
    release();
    throw err;
  }
  return {
    level,
    stop: () => rec.stop(),
    cancel: () => {
      rec.abort();
      close();
    },
  };
}
