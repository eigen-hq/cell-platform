// Polls and reloads can overlap: an older answer (or error) may arrive
// after a newer one. newest() hands out a guard per loader; only the newest
// call's outcome counts, an older one comes back as STALE and is dropped,
// whether it succeeded or failed.
export const STALE = Symbol("stale");

export function newest() {
  let seq = 0;
  return async <T>(answer: Promise<T>): Promise<T | typeof STALE> => {
    const mine = ++seq;
    try {
      const v = await answer;
      return mine === seq ? v : STALE;
    } catch (e) {
      if (mine !== seq) return STALE;
      throw e;
    }
  };
}

/**
 * Runs load one at a time: a call while it runs asks for one more run
 * after it, however many calls come. So reloads slower than the events
 * that ask for them still end with the newest state, instead of each one
 * making the one before STALE. After stop() nothing queued starts, so a
 * page that was left cannot outrun the next one. load handles its own
 * errors.
 */
export function coalesce(load: () => Promise<void>) {
  let running: Promise<void> | null = null;
  let again = false;
  let stopped = false;
  return {
    run(): Promise<void> {
      if (stopped) return Promise.resolve();
      if (running) {
        again = true;
        return running;
      }
      running = (async () => {
        try {
          do {
            again = false;
            await load();
          } while (again && !stopped);
        } finally {
          running = null;
        }
      })();
      return running;
    },
    stop() {
      stopped = true;
    },
  };
}

/**
 * Numbers the forms opened one after another in one place (a drawer):
 * open() starts a form and close() ends it. A save answered after its
 * form was closed or replaced is not current and must leave the open
 * form alone.
 */
export function turns() {
  let n = 0;
  return { open: () => ++n, close: () => void ++n, current: (t: number) => t === n };
}
