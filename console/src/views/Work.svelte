<script lang="ts">
  // What the agent did in one turn, folded to one line: the steps it took,
  // what it thought between them, and what each call gave back. While it
  // works the fold is open and its last step shimmers; while the model
  // thinks or writes (doing) that comes last, as it comes (E-248).
  import { plural } from "../lib/text";
  import type { Step } from "../lib/thread";
  import { stamp } from "../lib/time";
  import Icon from "../lib/ui/Icon.svelte";

  let {
    steps,
    live = false,
    doing = "",
    took = "",
    status = "",
  }: { steps: Step[]; live?: boolean; doing?: string; took?: string; status?: string } = $props();
  const calls = $derived(steps.filter((s) => s.kind === "call"));
  const last = $derived(calls.at(-1));
  const failed = $derived(calls.filter((s) => s.kind === "call" && s.failed).length);
</script>

<details class="work" class:live open={live}>
  <summary>
    <span class="mark" aria-hidden="true">{#if live}<span class="spinner"></span>{:else}<Icon name="check" size={13} stroke={2.2} />{/if}</span>
    {#if live}
      <span class="head"><strong>Working</strong> <span class="shimmer">{doing || (last ? `${last.label}${last.detail ? `, ${last.detail}` : ""}` : status || "Starting")}</span></span>
    {:else}
      <span class="head"><strong>{calls.length ? `Worked through ${plural(calls.length, "step")}` : "Thought it through"}</strong>{#if failed}<span class="bad">, {failed} refused</span>{/if}</span>
    {/if}
    {#if took}<span class="took mono">{took}</span>{/if}
    <span class="chev" aria-hidden="true"><Icon name="right" size={13} stroke={2} /></span>
  </summary>
  <ol class="trail">
    {#each steps as s, i (i)}
      <li class={s.kind} class:failed={s.kind === "call" && s.failed} class:now={live && (doing ? i === steps.length - 1 : s === last)}>
        <span class="dot" aria-hidden="true"></span>
        {#if s.kind === "call"}
          <details class="call">
            <summary>
              <span class="what">{s.label}</span>{#if s.detail}<span class="dt">{s.detail}</span>{/if}
              {#if s.output === null}<span class="wait">running</span>{:else if s.failed}<span class="wait bad">refused</span>{/if}
              <span class="sn mono">{s.step ? `step ${s.step}` : stamp(s.at)}</span>
            </summary>
            <div class="io">
              {#if s.args && s.args !== "{}"}<pre class="mono args">{s.name} {s.args}</pre>{/if}
              {#if s.output !== null}<pre class="mono">{s.output || "empty"}</pre>{/if}
            </div>
          </details>
        {:else}
          <p>{s.text}</p>
        {/if}
      </li>
    {:else}
      <li class="note"><span class="dot" aria-hidden="true"></span><p>Reading the task.</p></li>
    {/each}
  </ol>
</details>

<style>
  .work {
    margin: 0;
    border-radius: var(--radius-box);
  }
  .work > summary {
    display: flex;
    align-items: center;
    gap: 10px;
    width: fit-content;
    max-width: 100%;
    padding: 6px 12px 6px 8px;
    border-radius: 999px;
    font-size: 13px;
    color: var(--color-text);
    cursor: pointer;
    list-style: none;
    transition: background 120ms;
  }
  .work > summary::-webkit-details-marker {
    display: none;
  }
  .work > summary:hover {
    background: var(--color-hover);
  }
  .work > summary:focus-visible {
    outline: 2px solid var(--color-agent);
    outline-offset: 2px;
  }
  .mark {
    flex: none;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 20px;
    height: 20px;
    border-radius: 50%;
    background: var(--color-ok-tile);
    color: var(--color-ok);
  }
  .live .mark {
    background: var(--color-agent-tile);
  }
  .head {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .head strong {
    font-weight: 500;
    color: var(--color-ink);
  }
  .live .head strong {
    color: var(--color-agent-ink);
  }
  .bad {
    color: var(--color-warn-text);
  }
  .took {
    flex: none;
    font-size: 12px;
    color: var(--color-muted);
  }
  .chev {
    flex: none;
    display: inline-flex;
    color: var(--color-muted);
    transition: transform 160ms;
  }
  .work[open] > summary .chev {
    transform: rotate(90deg);
  }
  /* The steps hang from one line, a dot each: a call, a thought, a note. */
  .trail {
    position: relative;
    margin: 6px 0 4px 17px;
    padding: 0 0 0 18px;
    list-style: none;
    border-left: 1px solid var(--color-line);
  }
  .trail li {
    position: relative;
    padding: 5px 0;
    font-size: 13px;
  }
  .dot {
    position: absolute;
    top: 13px;
    left: -22.5px;
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--color-surface-2);
    border: 1.5px solid var(--color-line-strong);
  }
  .call .dot,
  li.call .dot {
    border-color: var(--color-ok-dot);
  }
  li.failed .dot {
    border-color: var(--color-warn-edge);
  }
  li.now .dot {
    border-color: var(--color-agent);
    background: var(--color-agent);
    animation: pulse 1.6s ease-in-out infinite;
  }
  .thought p,
  .note p,
  .said p {
    margin: 0;
    line-height: 1.5;
    white-space: pre-wrap;
    color: var(--color-muted);
  }
  .thought p {
    font-style: italic;
    display: -webkit-box;
    -webkit-line-clamp: 3;
    line-clamp: 3;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .said p {
    color: var(--color-text);
  }
  /* A thought as it comes shows its end, which the page keeps short. */
  li.now.thought p {
    display: block;
  }
  .note p {
    font-size: 12px;
  }
  .call summary {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 2px 8px;
    cursor: pointer;
    list-style: none;
    border-radius: 6px;
  }
  .call summary::-webkit-details-marker {
    display: none;
  }
  .call summary:hover .what {
    color: var(--color-ink);
    text-decoration: underline;
    text-decoration-color: var(--color-line-strong);
    text-underline-offset: 3px;
  }
  .what {
    color: var(--color-ink);
    font-weight: 450;
  }
  .dt {
    color: var(--color-text);
    overflow-wrap: anywhere;
  }
  .wait {
    font-size: 11.5px;
    color: var(--color-agent-ink);
  }
  .sn {
    margin-left: auto;
    font-size: 11.5px;
    color: var(--color-muted);
  }
  .io {
    display: grid;
    gap: 6px;
    margin-top: 8px;
  }
  .io pre {
    margin: 0;
    max-height: 260px;
    overflow: auto;
    padding: 10px 12px;
    border-radius: var(--radius-control);
    background: var(--color-surface-2);
    border: 1px solid var(--color-hairline);
    font-size: 11.5px;
    line-height: 1.5;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    color: var(--color-text);
  }
  .io .args {
    color: var(--color-muted);
  }
</style>
