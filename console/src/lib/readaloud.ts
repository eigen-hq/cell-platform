// Read aloud (E-210): the voice in the cell reads the answer; the text
// goes to no model provider. A second press stops it.

export type Reading = { playing: boolean; fetching: boolean; failed: string };

/**
 * Reads text aloud with the voice speak gets; onchange hears every change.
 * hush stops the reading, also one whose voice is still coming (that can
 * take minutes), and drops its failure.
 */
export function reader(speak: (text: string, signal: AbortSignal) => Promise<Blob>, onchange: (r: Reading) => void) {
  let voice: HTMLAudioElement | null = null;
  let asking: AbortController | null = null; // the request until it plays
  let failed = "";
  const tell = () => onchange({ playing: voice !== null, fetching: asking !== null, failed });
  function stop() {
    asking?.abort();
    asking = null;
    if (!voice) return;
    voice.pause();
    URL.revokeObjectURL(voice.src);
    voice = null;
  }
  function hush() {
    stop();
    failed = "";
    tell();
  }
  async function toggle(text: string) {
    if (voice) return hush();
    const ask = new AbortController();
    asking = ask;
    failed = "";
    tell();
    try {
      const wav = await speak(text, ask.signal);
      if (ask.signal.aborted) return;
      const a = new Audio(URL.createObjectURL(wav));
      a.onended = () => voice === a && hush();
      voice = a;
      tell();
      await a.play();
    } catch (e) {
      if (ask.signal.aborted) return; // hushed: the state is a newer one's
      stop();
      failed = e instanceof Error ? e.message : String(e);
    } finally {
      if (asking === ask) asking = null;
    }
    tell();
  }
  return { toggle, hush };
}
