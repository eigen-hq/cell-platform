// An agent's prose, read as a small set of marks: paragraphs, "- " lists,
// **bold** and `code`. Names the console knows (an app, a change) and
// evidence as the agent sees it in its tool results, [step N], become links. Parsed to tokens and drawn as nodes, never as HTML: the
// text may quote a log (E-254). Its patterns do not overlap: no backtracking on long text.

/** A name in the text the console can open, matched as written (an app's title, a change's name). */
export type Known = { text: string; kind: "app" | "change"; name: string };

export type Inline =
  | { t: "text"; v: string }
  | { t: "bold"; parts: Inline[] }
  | { t: "code"; v: string }
  | { t: "app" | "change"; v: string; name: string }
  | { t: "step"; v: string; n: number };

export type Block = { t: "p"; parts: Inline[] } | { t: "ul" | "ol"; items: Inline[][]; start?: number };

const escape = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

/** The inline marks of one line; each known name links at its first mention in linked. */
export function inline(text: string, known: Known[], linked = new Set<string>()): Inline[] {
  const out: Inline[] = [];
  // A title two apps share names neither: it stays text.
  const owners = new Map<string, Set<string>>();
  for (const k of known) owners.set(k.text, (owners.get(k.text) ?? new Set()).add(`${k.kind}/${k.name}`));
  const names = [...known].sort((a, b) => b.text.length - a.text.length).filter((k) => k.text.length > 2 && owners.get(k.text)!.size === 1);
  const byText = new Map(names.map((k) => [k.text, k]));
  const words = names.length ? `|(?<![\\w-])(${names.map((k) => escape(k.text)).join("|")})(?![\\w-])` : "";
  // code, bold, a step reference, then a known name.
  const re = new RegExp(`\`([^\`]+)\`|\\*\\*((?:\`[^\`]*\`|[^\`*]|\\*(?!\\*))+?)\\*\\*|\\[(step (\\d+))\\]${words}`, "g");
  let at = 0;
  const text_ = (v: string) => v && out.push({ t: "text", v });
  for (const m of text.matchAll(re)) {
    text_(text.slice(at, m.index));
    at = m.index + m[0].length;
    if (m[1] !== undefined) {
      // A code span that is exactly a known name or a step still links.
      const k = byText.get(m[1]);
      const step = /^\[(step (\d+))\]$/.exec(m[1]);
      if (k && !linked.has(`${k.kind}/${k.name}`)) {
        linked.add(`${k.kind}/${k.name}`);
        out.push({ t: k.kind, v: m[1], name: k.name });
      } else if (step) out.push({ t: "step", v: step[1]!, n: Number(step[2]) });
      else out.push({ t: "code", v: m[1] });
    }
    else if (m[2] !== undefined) out.push({ t: "bold", parts: inline(m[2], known, linked) });
    else if (m[3] !== undefined) out.push({ t: "step", v: m[3], n: Number(m[4]) });
    else {
      const k = byText.get(m[5]!)!;
      const key = `${k.kind}/${k.name}`;
      if (linked.has(key)) text_(m[0]);
      else {
        linked.add(key);
        out.push({ t: k.kind, v: m[0], name: k.name });
      }
    }
  }
  text_(text.slice(at));
  return out;
}

const bullet = /^\s*[-*•]\s+/;
const numbered = /^\s*\d+[.)]\s+/;

/** The blocks of a text: paragraphs split at blank lines, a run of list lines a list. */
export function prose(text: string, known: Known[] = []): Block[] {
  const linked = new Set<string>();
  const out: Block[] = [];
  // A code span over several lines is one piece: its lines are no paragraphs or list items.
  const spans: string[] = [];
  // Spans pair up in order, so a closing backtick never opens the next.
  const kept = text.trim().replace(/`[^`]*`/g, (m) => (m.includes("\n") ? `\u0000${spans.push(m) - 1}\u0000` : m));
  const back = (t: string) => t.replace(/\u0000(\d+)\u0000/g, (_, i: string) => spans[Number(i)]!);
  for (const para of kept.split(/\n\s*\n/)) {
    // Lines first, inline marks once an item or paragraph is whole.
    const raw: ({ t: "p"; text: string } | { t: "ul" | "ol"; items: string[]; start?: number })[] = [];
    for (const line of para.split("\n")) {
      const kind = bullet.test(line) ? "ul" : numbered.test(line) ? "ol" : null;
      const prev = raw.at(-1);
      if (kind) {
        const item = line.replace(kind === "ul" ? bullet : numbered, "");
        if (prev?.t === kind) prev.items.push(item);
        // A numbered list keeps its first number: a blank line may split it.
        else raw.push(kind === "ol" ? { t: kind, items: [item], start: parseInt(line) } : { t: kind, items: [item] });
      } else if (prev && prev.t !== "p" && /^\s+\S/.test(line)) {
        // An indented line goes on with the item above.
        prev.items[prev.items.length - 1] += `\n${line}`;
      } else if (line.trim()) {
        // Line breaks and indentation inside a paragraph stay: they may be part of a command.
        if (prev?.t === "p") prev.text += `\n${line}`;
        else raw.push({ t: "p", text: line });
      }
    }
    for (const r of raw) out.push(r.t === "p" ? { t: "p", parts: inline(back(r.text), known, linked) } : { ...r, items: r.items.map((i) => inline(back(i), known, linked)) });
  }
  return out;
}

/** The text without its marks, from its tokens: for one-line places and reading aloud. */
export function plain(text: string): string {
  const flat = (parts: Inline[]): string => parts.map((x) => (x.t === "bold" ? flat(x.parts) : x.v)).join("");
  return prose(text)
    .map((b) => (b.t === "p" ? flat(b.parts) : b.items.map((it, i) => (b.t === "ol" ? `${(b.start ?? 1) + i}. ` : "") + flat(it)).join("\n")))
    .join("\n\n");
}
