<script lang="ts">
  // A container's log as it grows: the last lines first, then each line as
  // the app prints it. It stays at the newest line until the reader scrolls
  // up. The run before a restart has ended, so it is read once.
  import { untrack } from "svelte";
  import { api } from "../lib/api/client";
  import { addPiece, lineOf } from "../lib/logtail";
  import { textOf } from "../lib/text";
  import Icon from "../lib/ui/Icon.svelte";

  let {
    app,
    pod,
    container,
    previous = false,
    restarts = 0,
  }: { app: string; pod: string; container: string; previous?: boolean; restarts?: number } = $props();

  let lines = $state.raw<string[]>([]);
  let phase = $state<"opening" | "live" | "ended" | "failed">("opening");
  let failed = $state("");
  let again = $state(0);
  let filter = $state("");
  let copied = $state("");
  let pinned = $state(true);
  let box = $state<HTMLDivElement>();
  // Set when the API ended a long stream: the next opening goes on from the
  // last line instead of starting over.
  let resuming = false;

  // Opens again for another container, another run, a restart, or a click.
  // The API ends a followed log after a while: a stream that lived long
  // opens again by itself; a short one says so and waits for a click.
  // The page's poll hands in new objects with the same names: only a real
  // change of a name or the run opens the log again.
  const key = $derived(JSON.stringify([app, pod, container, previous, restarts]));
  $effect(() => {
    void key;
    void again;
    const [name, p, c, before] = untrack(() => [app, pod, container, previous] as const);
    const ctrl = new AbortController();
    const resume = resuming;
    resuming = false;
    // The last line comes again when the log opens again: drop it once.
    let rest = "", pending = "", frame = 0, skip = resume ? untrack(() => lines.at(-1)) : undefined;
    const flush = () => {
      frame = 0;
      if (skip !== undefined) {
        const i = pending.indexOf("\n");
        if (i < 0) return;
        if (pending.slice(0, i) === skip) pending = pending.slice(i + 1);
        skip = undefined;
      }
      const s = addPiece(lines, rest, pending);
      pending = "";
      rest = s.rest;
      lines = s.lines;
    };
    if (!resume) {
      lines = [];
      phase = "opening";
      pinned = true;
    }
    failed = "";
    (async () => {
      const opened = Date.now();
      try {
        const r = await api.GET("/v0/apps/{name}/logs", {
          params: { path: { name }, query: { pod: p, container: c, previous: before, follow: !before, tail: before ? 1000 : resume ? 1 : 300 } },
          parseAs: "stream",
          signal: ctrl.signal,
        });
        if (!r.response.ok) textOf({ error: r.error, response: r.response }); // throws the API's message
        if (!before) phase = "live";
        if (r.data) {
          const reader = r.data.getReader();
          const text = new TextDecoder();
          for (;;) {
            const { value, done } = await reader.read();
            if (done) break;
            pending += text.decode(value, { stream: true });
            frame ||= requestAnimationFrame(flush);
          }
          pending += text.decode();
        }
        cancelAnimationFrame(frame);
        flush();
        if (rest) lines = addPiece(lines, rest, "\n").lines;
        if (ctrl.signal.aborted) return;
        if (!before && Date.now() - opened > 60_000) {
          resuming = true;
          again++;
        }
        else phase = "ended";
      } catch (e) {
        if (ctrl.signal.aborted) return;
        failed = e instanceof Error ? e.message : String(e);
        phase = "failed";
      }
    })();
    return () => {
      ctrl.abort();
      cancelAnimationFrame(frame);
    };
  });

  const needle = $derived(filter.trim().toLowerCase());
  const shown = $derived(needle ? lines.filter((l) => l.toLowerCase().includes(needle)) : lines);
  $effect(() => {
    void shown;
    if (pinned && box) box.scrollTop = box.scrollHeight;
  });
  const onscroll = () => box && (pinned = box.scrollTop + box.clientHeight >= box.scrollHeight - 24);
  function newest() {
    pinned = true;
    box?.scrollTo({ top: box.scrollHeight });
  }
  async function copy() {
    try {
      await navigator.clipboard.writeText(shown.join("\n"));
      copied = "Copied";
    } catch (e) {
      copied = `Not copied: ${e instanceof Error ? e.message : String(e)}`;
    }
    setTimeout(() => (copied = ""), 2000);
  }

  const status = $derived(
    phase === "opening"
      ? "Opening the log"
      : phase === "live"
        ? "Live"
        : phase === "failed"
          ? "No log"
          : previous
            ? "Before the restart, the last 1000 lines"
            : "The log stopped",
  );
</script>

<div class="logview">
  <div class="bar">
    <span class="state {phase}"><span class="dot" class:pulse-ok={phase === "live"} aria-hidden="true"></span>{status}</span>
    {#if phase === "ended" && !previous}<button class="go" onclick={() => again++}>Follow again</button>{/if}
    <span class="count">{needle ? `${shown.length} of ${lines.length}` : lines.length} lines</span>
    <label class="find"><span class="vh">Filter the log</span><input type="search" placeholder="Filter lines" bind:value={filter} autocomplete="off" spellcheck="false" /></label>
    <button class="tool" onclick={copy} disabled={!shown.length}><Icon name="copy" size={13} stroke={2} />{copied || "Copy"}</button>
  </div>
  {#if failed}<p class="fail" role="alert">{failed}</p>{/if}
  <div class="frame">
    <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
    <div class="body mono" role="log" aria-label="Log of {container}" tabindex="0" bind:this={box} {onscroll}>
      {#each shown as l, i (i)}
        {@const x = lineOf(l)}
        <div class="ln" class:warn={x.warn}><time>{x.time}</time><span>{x.text || " "}</span></div>
      {:else}
        <p class="nothing">{phase === "opening" ? "Reading the log." : needle ? "No line matches." : phase === "failed" ? "" : "The log is empty."}</p>
      {/each}
    </div>
    {#if !pinned}<button class="newest" onclick={newest}><Icon name="arrow" size={13} stroke={2.2} />Jump to newest</button>{/if}
  </div>
</div>

<style>
  .logview {
    display: grid;
    gap: 10px;
    min-width: 0;
  }
  .bar {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 14px;
    font-size: 13px;
    color: var(--color-text);
  }
  .state {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    color: var(--color-ink);
    font-weight: 500;
  }
  .dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--color-muted);
  }
  .live .dot {
    background: var(--color-ok);
  }
  .failed .dot {
    background: var(--color-warn);
  }
  .count {
    margin-left: auto;
    color: var(--color-muted);
    font-variant-numeric: tabular-nums;
  }
  .find {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    height: 30px;
    padding: 0 10px;
    border-radius: var(--radius-control);
    background: var(--color-surface-2);
    box-shadow: inset 0 0 0 1px var(--color-line);
    color: var(--color-muted);
  }
  .find:focus-within {
    box-shadow: inset 0 0 0 1px var(--color-line-strong), 0 0 0 3px var(--color-agent-wash);
  }
  .find input {
    width: 140px;
    border: 0;
    outline: 0;
    background: none;
    font-size: 13px;
    color: var(--color-ink);
  }
  .tool {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    height: 30px;
    padding: 0 10px;
    border: 0;
    border-radius: var(--radius-control);
    background: var(--color-surface-2);
    box-shadow: inset 0 0 0 1px var(--color-line);
    font-size: 13px;
    color: var(--color-text);
  }
  .tool:hover:not(:disabled) {
    color: var(--color-ink);
    background: var(--color-hover);
  }
  .frame {
    position: relative;
  }
  .body {
    height: clamp(300px, calc(100vh - 400px), 760px);
    padding: 10px 0;
    overflow: auto;
    border-radius: var(--radius-tile);
    background: var(--color-bg);
    box-shadow: inset 0 0 0 1px var(--color-line);
    font-size: 12px;
    line-height: 1.65;
    overscroll-behavior: contain;
  }
  .body:focus-visible {
    outline: 2px solid var(--color-agent);
    outline-offset: 2px;
  }
  .ln {
    display: grid;
    grid-template-columns: 84px minmax(0, 1fr);
    padding: 0 14px 0 0;
  }
  .ln:hover {
    background: var(--color-hover);
  }
  .ln time {
    padding-left: 14px;
    color: var(--color-muted);
    user-select: none;
  }
  .ln span {
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    color: var(--color-ink);
  }
  /* A line that warns or fails: a bar at its edge and warm text. */
  .ln.warn {
    background: color-mix(in srgb, var(--color-warn-bg) 55%, transparent);
    box-shadow: inset 2px 0 0 var(--color-warn);
  }
  .ln.warn span {
    color: var(--color-warn-text);
  }
  .nothing {
    margin: 0;
    padding: 6px 14px;
    color: var(--color-muted);
    font-family: var(--font-sans);
    font-size: 13px;
  }
  .newest {
    position: absolute;
    right: 14px;
    bottom: 14px;
    display: inline-flex;
    align-items: center;
    gap: 6px;
    height: 30px;
    padding: 0 12px;
    border: 0;
    border-radius: 999px;
    background: var(--color-ink);
    color: var(--color-on-ink);
    font-size: 12.5px;
    font-weight: 500;
    box-shadow: var(--shadow-menu);
  }
  .newest :global(svg) {
    transform: rotate(90deg);
  }
</style>
