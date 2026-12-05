<script lang="ts">
  // The ask box: an admin tells Ops in plain words what to look at or do,
  // about the cell or about one app (E-85). Ops answers in a task and
  // proposes changes, which wait for approval like every change. The ring
  // turns while the box may hand work to an agent. With reply, the box
  // answers the agent's question or follows up on its answer in that task
  // (E-99): the agent goes on from the conversation. Files go along with
  // either (E-209): picked, pasted or dropped, each uploads at once.
  import { api, must } from "../lib/api/client";
  import { accept, MAX_FILES, upload } from "../lib/attach";
  import Files from "../lib/ui/Files.svelte";
  import { itemPath } from "../lib/route";
  import { MAX_ASK } from "../lib/task";
  import Icon from "../lib/ui/Icon.svelte";
  import type { IconName } from "../lib/ui/icons";
  import Signal, { type Stroke } from "../lib/ui/Signal.svelte";
  import { append, edit } from "../lib/dictation";
  import { canSpeak, listen, type Listening } from "../lib/voice";

  let {
    app,
    title,
    suggestions = [],
    big = true,
    reply,
    onsent,
  }: {
    app?: string;
    title?: string;
    suggestions?: { text: string; icon: IconName; app?: string; title?: string }[];
    big?: boolean;
    reply?: { task: string; asked: boolean; working?: boolean };
    onsent?: () => void;
  } = $props();
  let input = $state("");
  // How hard Ops works on a new task (E-167): how long it thinks, how many
  // steps it gets and how much it checks. A reply keeps the task's.
  let effort = $state<"low" | "medium" | "high">("high");
  // Each level shows as rising bars, more lit for more work; the chosen one names itself.
  const EFFORTS = [
    { value: "low", label: "Quick", hint: "Quick: answers fast, up to 15 steps, checks only what the answer needs and says what it left out" },
    { value: "medium", label: "Balanced", hint: "Balanced: up to 25 steps, checks what the answer rests on" },
    { value: "high", label: "Thorough", hint: "Thorough: up to 40 steps, thinks longest, finds a second piece of evidence for the cause and checks each change" },
  ] as const;
  // The model a new task asks for (E-280): the agent's own or the cell's
  // by default, or one provider's model. Shown once there is a choice.
  let model = $state("");
  let models = $state<string[]>([]);
  $effect(() => {
    if (reply) return;
    api
      .GET("/v0/models")
      .then((m) => (models = (must(m).providers ?? []).map((p) => (p.provider === "cell" ? p.model : `${p.name}/${p.model}`))))
      .catch(() => {}); // Only the choice.
  });
  let busy = $state(false);
  // The files for this message: an image with a preview of its own, each
  // with its ID once uploaded or why it was not.
  let files = $state<{ file: File; url?: string; id?: string; error?: string }[]>([]);
  let picker: HTMLInputElement;
  let over = $state(false);
  const uploading = $derived(files.some((f) => !f.id && !f.error));
  const unsent = $derived(files.some((f) => f.error));
  let note = $state<{ text: string; bad?: boolean; task?: string } | null>(null);
  let box: HTMLTextAreaElement;
  let wrap: HTMLDivElement;
  let signal: Signal;
  // While you type or speak, the signal is the light: the border's comet and
  // glow step back, and come back once you stop.
  let typing = $state(false);
  let calm: ReturnType<typeof setTimeout> | undefined;
  let mic = $state<Listening | null>(null);
  let starting = $state(false);
  // The recording went to the speech model, which writes it down.
  let writing = $state(false);
  let setup: AbortController | null = null;
  // How much of the box's end dictation wrote (shown as not yet yours), the
  // words there that may still change, the box as dictation last saw it,
  // and whether anything was heard.
  let said = $state(0);
  let tail = "";
  let last = "";
  let spoke = false;
  let mirror = $state<HTMLElement>();
  // A submit, a suggestion or leaving the page drops a recording.
  function hush() {
    setup?.abort();
    mic?.cancel();
  }

  // Characters as the API counts them (code points, not UTF-16 units).
  const long = $derived([...input].length > MAX_ASK);
  const placeholder = $derived(
    reply
      ? reply.working
        ? "Add to the task while Ops works: it reads this before its next step."
        : reply.asked
          ? "Answer Ops."
          : "Follow up: ask Ops more, or tell it what to do next."
      : app
        ? `Ask Ops about ${title ?? app}, or hand off a task.`
        : "Ask anything about the cell or hand off a task.",
  );
  const label = $derived(reply ? "Reply to Ops" : app ? `Ask Ops about ${title ?? app}` : "Ask Ops about the cell");

  async function submit(e: SubmitEvent) {
    e.preventDefault();
    if (busy || !input.trim() || long || uploading || unsent) return;
    hush();
    busy = true;
    note = null;
    const attachments = files.flatMap((f) => (f.id ? [f.id] : []));
    const sent = attachments.length ? { attachments } : {};
    try {
      if (reply) {
        must(await api.POST("/v0/tasks/{name}/reply", { params: { path: { name: reply.task } }, body: { text: input.trim(), ...sent } }));
        note = { text: "Sent. Ops goes on from the conversation." };
        input = "";
        drop();
        onsent?.();
        return;
      }
      // A picked suggestion's app holds until the person clears it.
      const about = app ?? chosen?.app;
      const t = must(await api.POST("/v0/tasks", { body: { kind: "ask", ...(about ? { app: about } : {}), input: input.trim(), effort, ...(model && { model }), ...sent } }));
      note = { text: "Ops is on it. Restarts and updates of only version, tag, digest, title or resources can apply themselves when an admin asked; the rest waits for approval.", task: t.name };
      input = "";
      chosen = null;
      drop();
    } catch (err) {
      note = { text: err instanceof Error ? err.message : String(err), bad: true };
    } finally {
      busy = false;
    }
  }

  // Each file uploads as soon as it comes; one taken out meanwhile is
  // dropped by the API after a day. While a message sends, its files stay
  // as they are.
  function add(list: Iterable<File> | null | undefined) {
    if (busy) return;
    for (const file of list ?? []) {
      if (files.length >= MAX_FILES) {
        note = { text: `At most ${MAX_FILES} files go with one message.`, bad: true };
        return;
      }
      const f = { file, url: file.type.startsWith("image/") ? URL.createObjectURL(file) : undefined };
      files.push(f);
      const mine = files[files.length - 1]!; // the state's own copy, which the page follows
      upload(file)
        .then((a) => (mine.id = a.id))
        .catch((err: unknown) => {
          mine.error = err instanceof Error ? err.message : String(err);
          if (files.includes(mine)) note = { text: `${file.name}: ${mine.error}`, bad: true };
        });
    }
  }
  function remove(i: number) {
    if (busy) return;
    if (files[i]?.url) URL.revokeObjectURL(files[i].url);
    if (files[i]?.error && note?.text.startsWith(`${files[i].file.name}: `)) note = null;
    files.splice(i, 1);
  }
  function drop() {
    files.forEach((f) => f.url && URL.revokeObjectURL(f.url));
    files = [];
  }
  $effect(() => () => drop());
  // A pasted image goes along; pasted text stays text, even with a picture of it.
  function paste(e: ClipboardEvent) {
    const d = e.clipboardData;
    if (!d?.files.length || d.types.includes("text/plain")) return;
    e.preventDefault();
    add(d.files);
  }
  const carriesFiles = (e: DragEvent) => !!e.dataTransfer?.types.includes("Files");

  // Enter sends, Shift+Enter makes a new line.
  function key(e: KeyboardEvent) {
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
      e.preventDefault();
      (e.currentTarget as HTMLTextAreaElement).form?.requestSubmit();
    }
  }
  // Each keystroke answers with a pulse around the box, by its kind.
  let ruler: CanvasRenderingContext2D | null = null;
  function typed(e: Event) {
    const { inputType: t = "", data } = e as InputEvent;
    const kind: Stroke = t.startsWith("delete")
      ? "erase"
      : t === "insertFromPaste" || t === "insertFromDrop"
        ? "paste"
        : t === "insertLineBreak" || t === "insertParagraph" || /^[.,!?;:]$/.test(data ?? "")
          ? "break"
          : data === " "
            ? "space"
            : "char";
    // Where the caret is: the width of its line so far, wrapped to the box.
    const at = box.selectionStart ?? box.value.length;
    const line = box.value.slice(box.value.lastIndexOf("\n", at - 1) + 1, at);
    ruler ??= document.createElement("canvas").getContext("2d");
    if (ruler) ruler.font = getComputedStyle(box).font;
    const width = ruler?.measureText(line).width ?? 0;
    const [a, b] = [box.getBoundingClientRect(), wrap.getBoundingClientRect()];
    signal.stroke(kind, a.left - b.left + (width % (box.clientWidth || 1)), a.top - b.top);
    const next = edit(said, tail.length, last, box.value, box.selectionEnd);
    said = next.said;
    if (next.took) {
      // You typed into the words still coming: they are yours and stop changing.
      mic?.adopt();
      tail = "";
    }
    last = box.value;
    typing = true;
    clearTimeout(calm);
    calm = setTimeout(() => (typing = false), 900);
  }
  $effect(() => () => clearTimeout(calm));

  // Speaking writes into the box while you speak (E-168), always at its end
  // (E-171): you can type anywhere meanwhile, and each new word takes the
  // caret back to the end. The words show as not yet yours until you stop;
  // the ones still coming become yours once you type into them. The fog
  // around the box follows the voice.
  async function speak() {
    if (mic) return mic.stop();
    note = null;
    starting = true;
    const halt = (setup = new AbortController()).signal;
    try {
      mic = await listen({
        heard: (done, growing) => {
          spoke ||= !!(done || growing);
          const at = box.value.length - tail.length;
          const { put, tail: rest } = append(box.value, tail, done, growing);
          tail = rest;
          if (put === box.value.slice(at)) return; // nothing new: the caret stays where you put it
          said += put.length - (box.value.length - at);
          box.setRangeText(put, at, box.value.length, "end");
          box.scrollTop = box.scrollHeight;
          input = last = box.value;
        },
        writing: () => (writing = true),
        end: (failure) => {
          mic = null;
          writing = false;
          said = 0;
          tail = "";
          note = failure ? { text: failure, bad: true } : spoke ? null : { text: "Nothing was heard. Speak a little closer to the microphone." };
          box?.focus(); // gone when the page closed while listening
        },
      }, halt);
      spoke = false;
      last = box.value;
    } catch (err) {
      if (!halt.aborted) note = { text: err instanceof Error ? err.message : String(err), bad: true };
    } finally {
      starting = false;
      setup = null;
    }
  }
  $effect(() => () => hush());
  // The mirror scrolls with the box.
  $effect(() => {
    void input;
    if (mirror) mirror.scrollTop = box.scrollTop;
  });

  /** Starts the box with a text, for example what a reply is about; a suggestion about an app asks about that app. */
  export function pick(text: string, about = "", title = about) {
    hush();
    input = text;
    chosen = about ? { app: about, title } : null;
    box.focus();
  }
  // The app a picked suggestion is about, shown in the box until cleared or sent.
  let chosen = $state<{ app: string; title: string } | null>(null);
  $effect(() => {
    if (!input.trim()) chosen = null;
  });
</script>

<div class="wrap" class:big class:over class:ring-fast={busy} class:active={typing || !!mic} bind:this={wrap}>
  <!-- The border's glow: the same comet, blurred, so the two turn as one. -->
  <div class="halo" aria-hidden="true"><div class="ring-spin"></div></div>
  <Signal bind:this={signal} voice={writing ? null : (mic?.level ?? null)} />
  <form
    class="ring"
    onsubmit={submit}
    aria-label={reply || app ? label : "Hand off to an agent"}
    ondragover={(e) => carriesFiles(e) && (e.preventDefault(), (over = true))}
    ondragleave={(e) => !e.currentTarget.contains(e.relatedTarget as Node | null) && (over = false)}
    ondrop={(e) => {
      over = false;
      if (!e.dataTransfer?.files.length) return;
      e.preventDefault();
      add(e.dataTransfer.files);
    }}
  >
    <div class="ring-spin" aria-hidden="true"></div>
    <div class="face">
      <label>
        <span class="vh">{label}</span>
        <span class="words">
          <textarea
            bind:this={box}
            bind:value={input}
            class:said={said > 0}
            onkeydown={key}
            oninput={typed}
            onpaste={paste}
            onscroll={() => mirror && (mirror.scrollTop = box.scrollTop)}
            rows="1"
            placeholder={writing ? "Writing down what you said." : mic ? "Listening. Say what Ops should do, then stop." : placeholder} aria-label="What should Ops do?" aria-invalid={long}></textarea>
          <!-- A textarea paints its text in one style: while dictating, this
               copy paints it over the box, the dictated words grey and
               slanted, and the box keeps only its caret and selection. -->
          {#if said}<span class="mirror" bind:this={mirror} aria-hidden="true">{input.slice(0, input.length - said)}<span class="heard">{input.slice(input.length - said)}</span>{"\u200b"}</span>{/if}
        </span>
      </label>
      {#if files.length}
        <div class="files">
          <Files files={files.map((f) => ({ name: f.file.name, mediaType: f.file.type, size: f.file.size, url: f.url, busy: !f.id && !f.error, error: f.error }))} onremove={busy ? undefined : remove} />
        </div>
      {/if}
      <div class="foot">
        {#if chosen && !app}
          <button type="button" class="chip about" onclick={() => (chosen = null)} aria-label="Ask about the whole cell instead of {chosen.title}" title="Ask about the whole cell instead">
            <span class="ic"><Icon name="apps" size={13} stroke={2} /></span>About {chosen.title}<Icon name="x" size={12} stroke={2} />
          </button>
        {:else}
          {#each suggestions as s (s.text)}
            <button type="button" class="chip" onclick={() => pick(s.text, s.app, s.title)}><span class="ic"><Icon name={s.icon} size={13} stroke={2} /></span>{s.text}</button>
          {/each}
        {/if}
        <span class="space"></span>
        {#if !reply && models.length > 1}
          <select class="model" bind:value={model} aria-label="Model for this task" title="The model this task asks for">
            <option value="">Usual model</option>
            {#each models as m (m)}<option value={m}>{m}</option>{/each}
          </select>
        {/if}
        {#if !reply}
          <div class="effort" role="radiogroup" aria-label="How hard Ops works">
            <!-- One meter: a bar per level, lit up to the chosen one; its name shows on hover. -->
            {#each EFFORTS as e, i (e.value)}
              <label class="lvl" class:lit={i <= EFFORTS.findIndex((x) => x.value === effort)} data-tip={e.label}>
                <input class="vh" type="radio" name="effort" value={e.value} aria-label={e.hint} bind:group={effort} />
                <i aria-hidden="true"></i>
              </label>
            {/each}
            <span class="now" aria-hidden="true">{EFFORTS.find((x) => x.value === effort)?.label}</span>
          </div>
        {/if}
        <input bind:this={picker} type="file" multiple {accept} hidden onchange={(e) => (add(e.currentTarget.files), (e.currentTarget.value = ""))} />
        <button type="button" class="mic" onclick={() => picker.click()} disabled={busy || files.length >= MAX_FILES} aria-label="Attach files" title="Attach images, PDFs or text files: up to {MAX_FILES}, 5 MB each, text up to 32 KB">
          <Icon name="attach" size={17} stroke={2} />
        </button>
        {#if canSpeak}
          <button type="button" class="mic" class:on={mic} class:writing onclick={speak} disabled={starting || writing || busy} aria-pressed={!!mic} aria-label={writing ? "Writing down" : mic ? "Stop and write down" : "Speak"} title={writing ? "Writing down what you said" : mic ? "Stop and write down" : "Speak; the cell writes it down, no provider hears it"}>
            <Icon name="mic" size={17} stroke={2} />
          </button>
        {/if}
        <button type="submit" class="go-btn" disabled={busy || !input.trim() || long || uploading || unsent} title={uploading ? "Wait for the files to upload" : unsent ? "Remove the files that were not sent" : undefined}>
          {reply ? (busy ? "Sending" : reply.working ? "Send" : "Reply") : busy ? "Handing off" : "Hand off"}<Icon name="arrow" size={14} stroke={2.2} />
        </button>
      </div>
    </div>
  </form>
</div>
<p class="hint" class:warn={long || note?.bad} role={note ? "status" : undefined}>
  {#if long}
    At most {MAX_ASK} characters.
  {:else if note}
    {note.text}
    {#if note.task}<a class="go" href={itemPath("/agents", note.task)}>Follow Ops<Icon name="right" size={13} stroke={2} /></a>{/if}
  {:else}
    <Icon name="shield" size={13} stroke={2} />
    {reply
      ? "Ops goes on from this conversation. Restarts and updates of only version, tag, digest, title or resources can apply themselves for admins; the rest waits for approval. No keys or passwords here."
      : app
      ? `Ops reads ${title ?? app}: its state, pods, logs and changes. Restarts and updates of only version, tag, digest, title or resources can apply themselves for admins; the rest waits for approval. No keys or passwords here.`
      : "Ops reads the cell through the platform: apps, machines and changes. Restarts and updates of only version, tag, digest, title or resources can apply themselves for admins; the rest waits for approval. No keys or passwords here."}
  {/if}
</p>

<style>
  .wrap {
    position: relative;
    isolation: isolate;
  }
  form {
    padding: 1.5px;
    border-radius: var(--radius-hero);
    background: var(--color-line);
    box-shadow: var(--shadow-raised);
    transition: background-color 0.3s ease;
  }
  /* Focus tints the whole border toward the agent. */
  .wrap:focus-within form {
    background: color-mix(in oklch, var(--color-line), var(--color-agent) 45%);
  }
  .halo {
    position: absolute;
    inset: 0;
    z-index: -1;
    overflow: hidden;
    border-radius: var(--radius-hero);
    filter: blur(10px);
    opacity: 0.4;
  }
  .big .halo {
    filter: blur(16px);
    opacity: 0.6;
  }
  .halo,
  form > :global(.ring-spin) {
    transition: opacity 1.6s ease;
  }
  .active .halo,
  .active form > :global(.ring-spin) {
    opacity: 0.12;
    transition-duration: 0.3s;
  }
  .face {
    position: relative;
    z-index: 1;
    border-radius: 20.5px;
    background: var(--color-surface);
  }
  label {
    display: block;
    padding: 20px 22px 10px;
  }
  textarea {
    display: block;
    width: 100%;
    min-height: 40px;
    max-height: 240px;
    field-sizing: content;
    resize: none;
    border: 0;
    outline: 0;
    padding: 8px 0;
    background: transparent;
    font-size: 15px;
    line-height: 1.5;
    color: var(--color-ink);
  }
  .big textarea {
    font-size: 18px;
    letter-spacing: -0.01em;
  }
  textarea::placeholder {
    color: var(--color-muted);
  }
  .words {
    display: block;
    position: relative;
  }
  /* The mirror wraps exactly as the box does, or the caret drifts off the
     text: same box, padding, type and wrapping, scrolled with it. Geist has
     no italic, so the slant is synthesized and keeps every letter's width. */
  .mirror {
    position: absolute;
    inset: 0;
    overflow: hidden auto;
    scrollbar-color: transparent transparent;
    padding: 8px 0;
    font-size: 15px;
    line-height: 1.5;
    white-space: pre-wrap;
    overflow-wrap: break-word;
    color: var(--color-ink);
    pointer-events: none;
  }
  .big .mirror {
    font-size: 18px;
    letter-spacing: -0.01em;
  }
  /* As global.css sets it for the box on a phone. */
  @media (max-width: 720px) {
    .mirror {
      font-size: 16px !important;
    }
  }
  .heard {
    color: var(--color-muted);
    font-style: italic;
  }
  textarea.said {
    color: transparent;
    caret-color: var(--color-ink);
  }
  textarea.said::selection {
    color: transparent;
  }
  .over form {
    background: var(--color-agent);
  }
  .files {
    padding: 0 22px 6px;
  }
  .foot {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
    padding: 6px 14px 14px 20px;
  }
  .chip {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    height: 32px;
    padding: 0 12px 0 5px;
    border: 1px solid var(--color-chip-line);
    border-radius: var(--radius-control);
    background: transparent;
    font-size: 13px;
    transition: background-color 0.16s ease;
  }
  .chip:hover {
    background: var(--color-hover);
  }
  .chip.about {
    border-color: var(--color-agent-edge);
    color: var(--color-agent-ink);
  }
  .ic {
    width: 22px;
    height: 22px;
    border-radius: 7px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    background: var(--color-tile);
    box-shadow: 0 0 0 1px var(--color-line);
  }
  .space {
    flex: 1;
  }
  .model {
    max-width: 12rem;
    height: 28px;
    padding: 0 8px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-control);
    background: none;
    color: var(--color-text);
    font: 12px var(--font-mono);
    text-overflow: ellipsis;
  }
  .effort {
    display: inline-flex;
    align-items: flex-end;
    height: 40px;
    padding: 0;
    border: 1px solid var(--color-chip-line);
    border-radius: var(--radius-tile);
  }
  .lvl {
    position: relative;
    display: inline-flex;
    align-items: flex-end;
    height: 100%;
    padding: 0 9.5px 12px;
    cursor: pointer;
  }
  .lvl i {
    width: 5px;
    border-radius: 1.5px;
    background: var(--color-line-strong);
    transition: background-color 0.16s ease;
  }
  .lvl:nth-child(1) i {
    height: 7px;
  }
  .lvl:nth-child(2) i {
    height: 11px;
  }
  .lvl:nth-child(3) i {
    height: 15px;
  }
  .lvl.lit i {
    background: var(--color-agent);
  }
  /* Hover previews the level: the bars up to the one under the pointer. */
  .effort:hover .lvl i {
    background: var(--color-line-strong);
  }
  .effort:hover .lvl:hover i,
  .effort:hover .lvl:has(~ .lvl:hover) i {
    background: var(--color-muted);
  }
  .effort:hover .lvl.lit:hover i,
  .effort:hover .lvl.lit:has(~ .lvl:hover) i {
    background: var(--color-agent);
  }
  .lvl::after {
    content: attr(data-tip);
    position: absolute;
    bottom: calc(100% + 8px);
    left: 50%;
    translate: -50% 4px;
    padding: 4px 8px;
    border-radius: 6px;
    background: var(--color-tile);
    box-shadow: 0 0 0 1px var(--color-line);
    color: var(--color-ink);
    font-size: 12px;
    white-space: nowrap;
    pointer-events: none;
    opacity: 0;
    transition: opacity 0.12s ease, translate 0.12s ease;
  }
  .lvl:hover::after,
  .lvl:has(:focus-visible)::after {
    opacity: 1;
    translate: -50% 0;
  }
  /* No hover on a touch screen: the chosen level's name shows beside the bars. */
  .now {
    display: none;
  }
  @media (hover: none) {
    .now {
      display: inline;
      align-self: center;
      padding: 0 10px 0 2px;
      font-size: 12.5px;
      color: var(--color-muted);
    }
  }
  .lvl:has(:focus-visible) {
    outline: 2px solid var(--color-agent);
    outline-offset: -2px;
    border-radius: 6px;
  }
  .mic {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 40px;
    height: 40px;
    border: 1px solid var(--color-chip-line);
    border-radius: var(--radius-tile);
    background: transparent;
    color: var(--color-muted);
    transition: background-color 0.16s ease, color 0.16s ease;
  }
  .mic:hover {
    background: var(--color-hover);
    color: var(--color-ink);
  }
  .mic.on {
    border-color: transparent;
    background: var(--color-agent);
    color: var(--color-on-ink);
  }
  .go-btn {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    height: 40px;
    padding: 0 16px 0 18px;
    border: 0;
    border-radius: var(--radius-tile);
    background: var(--color-ink);
    color: var(--color-on-ink);
    font-weight: 500;
  }
  .hint {
    display: flex;
    align-items: center;
    gap: 7px;
    margin: 14px 0 0 4px;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .hint > :global(svg) {
    flex: none;
  }
  .hint.warn {
    color: var(--color-warn-text);
  }
</style>
