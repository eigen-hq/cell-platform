<script lang="ts">
  // The ask box: an admin tells Ops in plain words what to look at or do,
  // about the cell or about one app (E-85). Ops answers in a task and
  // proposes changes, which wait for approval like every change. The ring
  // turns while the box may hand work to an agent. With reply, the box
  // answers the agent's question or follows up on its answer in that task
  // (E-99): the agent goes on from the conversation.
  import { api, must } from "../lib/api/client";
  import { itemPath } from "../lib/route";
  import { MAX_ASK } from "../lib/task";
  import Icon from "../lib/ui/Icon.svelte";
  import type { IconName } from "../lib/ui/icons";
  import Signal, { type Stroke } from "../lib/ui/Signal.svelte";
  import { follow, write, type Range } from "../lib/dictation";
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
    suggestions?: { text: string; icon: IconName }[];
    big?: boolean;
    reply?: { task: string; asked: boolean };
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
  let busy = $state(false);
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
  // Where the words go while you speak, the box as dictation last saw it,
  // and whether anything was heard.
  let range: Range | null = null;
  let last = "";
  let spoke = false;
  // A submit, a suggestion or leaving the page drops a recording.
  function hush() {
    setup?.abort();
    mic?.cancel();
  }

  // Characters as the API counts them (code points, not UTF-16 units).
  const long = $derived([...input].length > MAX_ASK);
  const placeholder = $derived(
    reply
      ? reply.asked
        ? "Answer Ops."
        : "Follow up: ask Ops more, or tell it what to do next."
      : app
        ? `Ask Ops about ${title ?? app}, or hand off a task.`
        : "Ask anything about the cell or hand off a task.",
  );
  const label = $derived(reply ? "Reply to Ops" : app ? `Ask Ops about ${title ?? app}` : "Ask Ops about the cell");

  async function submit(e: SubmitEvent) {
    e.preventDefault();
    if (busy || !input.trim() || long) return;
    hush();
    busy = true;
    note = null;
    try {
      if (reply) {
        must(await api.POST("/v0/tasks/{name}/reply", { params: { path: { name: reply.task } }, body: { text: input.trim() } }));
        note = { text: "Sent. Ops goes on from the conversation." };
        input = "";
        onsent?.();
        return;
      }
      const t = must(await api.POST("/v0/tasks", { body: { kind: "ask", ...(app ? { app } : {}), input: input.trim(), effort } }));
      note = { text: "Ops is on it. What it wants changed waits for your approval.", task: t.name };
      input = "";
    } catch (err) {
      note = { text: err instanceof Error ? err.message : String(err), bad: true };
    } finally {
      busy = false;
    }
  }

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
    if (range) {
      const next = follow(range, last, box.value, box.selectionEnd);
      if (next) range = next;
      else adopt();
    }
    last = box.value;
    typing = true;
    clearTimeout(calm);
    calm = setTimeout(() => (typing = false), 900);
  }
  $effect(() => () => clearTimeout(calm));

  // Speaking writes into the box at the caret while you speak (E-168): you
  // can type around the words, and the words still coming become yours once
  // you click or type into them. The fog around the box follows the voice.
  async function speak() {
    if (mic) return mic.stop();
    note = null;
    starting = true;
    const halt = (setup = new AbortController()).signal;
    try {
      mic = await listen({
        heard: (done, growing) => {
          if (!range) return;
          spoke ||= !!(done || growing);
          const { put, range: next } = write(box.value, range, done, growing);
          // The caret rides along at the end of the words, or stays where you put it.
          const along = box.selectionStart === range.end && box.selectionEnd === range.end;
          box.setRangeText(put, range.start, range.end, along ? "end" : "preserve");
          input = last = box.value;
          range = next;
        },
        writing: () => (writing = true),
        end: (failure) => {
          mic = null;
          writing = false;
          range = null;
          note = failure ? { text: failure, bad: true } : spoke ? null : { text: "Nothing was heard. Speak a little closer to the microphone." };
          box?.focus(); // gone when the page closed while listening
        },
      }, halt);
      spoke = false;
      last = box.value;
      range = { start: box.selectionEnd, end: box.selectionEnd };
    } catch (err) {
      if (!halt.aborted) note = { text: err instanceof Error ? err.message : String(err), bad: true };
    } finally {
      starting = false;
      setup = null;
    }
  }
  $effect(() => () => hush());

  // A click into the words still coming makes them yours: they stop
  // changing, and the next words go to the caret.
  function adopt() {
    mic?.adopt();
    range = { start: box.selectionEnd, end: box.selectionEnd };
  }
  function clicked() {
    if (range && box.selectionEnd > range.start && box.selectionStart < range.end) adopt();
  }

  /** Starts the box with a text, for example what a reply is about. */
  export function pick(text: string) {
    hush();
    input = text;
    box.focus();
  }
</script>

<div class="wrap" class:big class:ring-fast={busy} class:active={typing || !!mic} bind:this={wrap}>
  <!-- The border's glow: the same comet, blurred, so the two turn as one. -->
  <div class="halo" aria-hidden="true"><div class="ring-spin"></div></div>
  <Signal bind:this={signal} voice={writing ? null : (mic?.level ?? null)} />
  <form class="ring" onsubmit={submit} aria-label={reply || app ? label : "Hand off to an agent"}>
    <div class="ring-spin" aria-hidden="true"></div>
    <div class="face">
      <label>
        <span class="vh">{label}</span>
        <textarea
          bind:this={box}
          bind:value={input}
          onkeydown={key}
          oninput={typed}
          onclick={clicked}
          rows="1"
          placeholder={writing ? "Writing down what you said." : mic ? "Listening. Say what Ops should do, then stop." : placeholder} aria-label="What should Ops do?" aria-invalid={long}></textarea>
      </label>
      <div class="foot">
        {#each suggestions as s (s.text)}
          <button type="button" class="chip" onclick={() => pick(s.text)}><span class="ic"><Icon name={s.icon} size={13} stroke={2} /></span>{s.text}</button>
        {/each}
        <span class="space"></span>
        {#if !reply}
          <div class="effort" role="radiogroup" aria-label="How hard Ops works">
            {#each EFFORTS as e, i (e.value)}
              <label class="lvl" class:on={effort === e.value} title={e.hint}>
                <input class="vh" type="radio" name="effort" value={e.value} aria-label={e.label} bind:group={effort} />
                <span class="bars" aria-hidden="true">{#each [0, 1, 2] as b (b)}<i class:lit={b <= i}></i>{/each}</span>
                <span class="name" class:vh={effort !== e.value}>{e.label}</span>
              </label>
            {/each}
          </div>
        {/if}
        {#if canSpeak}
          <button type="button" class="mic" class:on={mic} class:writing onclick={speak} disabled={starting || writing || busy} aria-pressed={!!mic} aria-label={writing ? "Writing down" : mic ? "Stop and write down" : "Speak"} title={writing ? "Writing down what you said" : mic ? "Stop and write down" : "Speak; the cell writes it down, no provider hears it"}>
            <Icon name="mic" size={17} stroke={2} />
          </button>
        {/if}
        <button type="submit" class="go-btn" disabled={busy || !input.trim() || long}>
          {reply ? (busy ? "Sending" : "Reply") : busy ? "Handing off" : "Hand off"}<Icon name="arrow" size={14} stroke={2.2} />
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
      ? "Ops goes on from this conversation. Every change it proposes waits for your approval. No keys or passwords here."
      : app
      ? `Ops reads ${title ?? app}: its state, pods, logs and changes. Every change it proposes waits for your approval. No keys or passwords here.`
      : "Ops reads the cell through the platform: apps, machines and changes. Every change it proposes waits for your approval. No keys or passwords here."}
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
  .effort {
    display: inline-flex;
    align-items: center;
    gap: 2px;
    height: 40px;
    padding: 3px;
    border: 1px solid var(--color-chip-line);
    border-radius: var(--radius-tile);
  }
  .lvl {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    height: 100%;
    padding: 0 9px;
    border-radius: 9px;
    font-size: 13px;
    color: var(--color-muted);
    cursor: pointer;
    transition: background-color 0.16s ease, color 0.16s ease;
  }
  .lvl:hover {
    background: var(--color-hover);
    color: var(--color-ink);
  }
  .lvl.on {
    background: var(--color-tile);
    box-shadow: 0 0 0 1px var(--color-line);
    color: var(--color-ink);
    padding-right: 11px;
  }
  .lvl:has(:focus-visible) {
    outline: 2px solid var(--color-agent);
    outline-offset: 1px;
  }
  .bars {
    display: inline-flex;
    align-items: flex-end;
    gap: 2px;
    height: 13px;
  }
  .bars i {
    width: 3px;
    border-radius: 1px;
    background: var(--color-line-strong);
  }
  .bars i:nth-child(1) {
    height: 5px;
  }
  .bars i:nth-child(2) {
    height: 9px;
  }
  .bars i:nth-child(3) {
    height: 13px;
  }
  .bars i.lit {
    background: currentColor;
  }
  .lvl.on .bars i.lit {
    background: var(--color-agent);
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
