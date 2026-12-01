// Answers of text endpoints (logs): openapi-fetch leaves out an empty body
// and parses a JSON error into an object, so both need a look.

/** The text of a successful answer, or an error with the API's own message. */
export function textOf(r: { data?: string; error?: unknown; response: { ok: boolean; status: number } }): string {
  if (r.response.ok) return r.data ?? "";
  let e = r.error;
  if (typeof e === "string") {
    try {
      e = JSON.parse(e);
    } catch {
      if (e) throw new Error(e as string);
    }
  }
  const msg = (e as { error?: unknown } | undefined)?.error;
  throw new Error(typeof msg === "string" && msg ? msg : `The API answered HTTP ${r.response.status}.`);
}

/** A machine's name without the prefix of the local tools that made it. */
export const machineName = (name: string) => name.replace(/^lima-|^k3d-/, "");

// Go's strings.TrimSpace: Unicode white space, which JavaScript's trim
// counts differently (U+0085 and U+FEFF). A scan from both ends, as a
// regular expression for the end takes quadratic time.
const space = /[\t\n\v\f\r \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]/;
export function trimSpace(s: string) {
  let [i, j] = [0, s.length];
  while (i < j && space.test(s.charAt(i))) i++;
  while (j > i && space.test(s.charAt(j - 1))) j--;
  return s.slice(i, j);
}

/** A shared entry's body as the API stores it: NUL replaced, trimmed. */
export const storedBody = (s: string) => trimSpace(s.replaceAll("\0", "�"));

/** UTF-8 bytes, as the API counts them. */
export const bytes = (s: string) => new TextEncoder().encode(s).length;

/** A file's text, if it is UTF-8: read as UTF-8, a file in another encoding would load with its characters changed. */
export async function utf8(f: File) {
  const raw = await f.arrayBuffer();
  try {
    return new TextDecoder("utf-8", { fatal: true }).decode(raw);
  } catch {
    throw new Error(`${f.name} is no UTF-8 text: save it as UTF-8 and load it again.`);
  }
}

/** What a shared entry's form sends: the fields as the API stores them. */
export const asStored = <T extends { title: string; body: string; ref: string }>(f: T): T => ({ ...f, title: trimSpace(f.title), body: storedBody(f.body), ref: trimSpace(f.ref) });
/** A shared entry's link when the browser can open it: some links the API takes (an IPv6 zone) it cannot. */
export function opens(ref?: string) {
  if (!ref || !/^https?:\/\//i.test(ref)) return undefined;
  try {
    new URL(ref); // URL.canParse is newer than the browsers the console runs in
    return ref;
  } catch {
    return undefined;
  }
}

/** A count with its noun: "1 app", "3 apps", "2 people". */
export const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;
