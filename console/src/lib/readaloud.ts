// Read aloud (E-210): the voice in the cell reads the answer; the text
// goes to no model provider. A second press stops it.

// held: the browser kept the voice from playing without a fresh click
// (Safari, after a voice that took long); the next press plays it.
export type Reading = { playing: boolean; fetching: boolean; held: boolean; failed: string };

/**
 * Reads text aloud with the voice speak gets; onchange hears every change.
 * hush stops the reading, also one whose voice is still coming (that can
 * take minutes), and drops its failure.
 */
export function reader(speak: (text: string, signal: AbortSignal) => Promise<Blob>, onchange: (r: Reading) => void) {
  let voice: HTMLAudioElement | null = null;
  let asking: AbortController | null = null; // the request until it plays
  let held = false;
  let failed = "";
  const tell = () => onchange({ playing: voice !== null && !held, fetching: asking !== null, held, failed });
  function stop() {
    asking?.abort();
    asking = null;
    held = false;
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
    if (voice && held) {
      held = false;
      tell();
      return voice.play().catch((e) => {
        stop();
        failed = e instanceof Error ? e.message : String(e);
        tell();
      });
    }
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
      if (voice && e instanceof DOMException && e.name === "NotAllowedError") {
        held = true;
      } else {
        stop();
        failed = e instanceof Error ? e.message : String(e);
      }
    } finally {
      if (asking === ask) asking = null;
    }
    tell();
  }
  return { toggle, hush };
}
