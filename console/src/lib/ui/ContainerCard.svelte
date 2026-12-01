<script lang="ts">
  // One container at a glance: its state, what it uses of its limits and
  // how it last ended. With onopen it is a button that opens the details.
  // Knows nothing about the API, so an agent's answer can show it too.
  import { dot, imageOf, mb, processor, tight, word, type Container, type Pod } from "../container";
  import { plural } from "../text";
  import { ago } from "../time";
  import Icon from "./Icon.svelte";
  import Meter from "./Meter.svelte";

  let { pod, container: c, onopen }: { pod: Pod; container: Container; onopen?: () => void } = $props();
  const tone = $derived(dot(c));
</script>

{#snippet body()}
  <span class="top">
    <span class="dot {tone}" aria-hidden="true"></span>
    <strong class="name">{c.name}</strong>
    <span class="word {tone}">{word(c)}</span>
    {#if onopen}<span class="chev" aria-hidden="true"><Icon name="right" size={14} stroke={2} /></span>{/if}
  </span>
  <span class="meta mono" title="{c.image} in {pod.name}">{imageOf(c)}</span>
  <span class="meta">started {ago(pod.createdAt)}{c.restarts ? `, ${plural(c.restarts, "restart")}` : ""}</span>
  <span class="meters">
    <Meter label="Memory" used={c.memoryUsed} limit={c.memoryLimit} format={mb} hot={tight(c)} />
    <Meter label="Processor" used={c.cpuUsed} limit={c.cpuLimit} format={processor} />
  </span>
  {#if c.lastExit}
    <span class="exit" class:bad={tone === "bad"}>Last exit {ago(c.lastExit.at)}: {c.lastExit.reason}, code {c.lastExit.exitCode}</span>
  {/if}
{/snippet}

{#if onopen}
  <button type="button" class="card" onclick={onopen}>{@render body()}</button>
{:else}
  <div class="card">{@render body()}</div>
{/if}

<style>
  .card {
    display: grid;
    gap: 4px;
    width: 100%;
    padding: 16px 18px 16px;
    border: 0;
    border-radius: var(--radius-box);
    background: var(--color-surface);
    box-shadow: inset 0 0 0 1px var(--color-line);
    color: inherit;
    font: inherit;
    text-align: left;
  }
  button.card {
    cursor: pointer;
    transition: box-shadow 0.16s ease, transform 0.16s ease;
  }
  button.card:hover {
    box-shadow: inset 0 0 0 1px var(--color-line-strong), var(--shadow-raised);
  }
  button.card:hover .chev {
    color: var(--color-ink);
    transform: translateX(2px);
  }
  button.card:focus-visible {
    outline: 2px solid var(--color-agent);
    outline-offset: 2px;
  }
  .top {
    display: flex;
    align-items: center;
    gap: 10px;
    min-width: 0;
    margin-bottom: 4px;
  }
  .name {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-size: 15px;
    font-weight: 500;
    color: var(--color-ink);
  }
  .dot {
    flex: none;
    width: 9px;
    height: 9px;
    border-radius: 50%;
    background: var(--color-muted);
  }
  .dot.ok {
    background: var(--color-ok);
  }
  .dot.bad {
    background: var(--color-warn);
    box-shadow: 0 0 0 3px var(--color-warn-bg);
  }
  .word {
    flex: none;
    padding: 1px 8px;
    border-radius: var(--radius-chip);
    background: var(--color-tile);
    font-size: 12px;
    color: var(--color-text);
  }
  .word.ok {
    background: var(--color-ok-tile);
    color: var(--color-ok);
  }
  .word.bad {
    background: var(--color-warn-bg);
    color: var(--color-warn-text);
  }
  .chev {
    margin-left: auto;
    color: var(--color-muted);
    transition: transform 0.16s ease, color 0.16s ease;
  }
  .meta {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .meta.mono {
    font-size: 12px;
    color: var(--color-text);
  }
  .meters {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 16px;
    margin-top: 12px;
  }
  .exit {
    margin-top: 10px;
    padding-top: 10px;
    border-top: 1px solid var(--color-hairline);
    font-size: 12.5px;
    color: var(--color-text);
  }
  .exit.bad {
    color: var(--color-warn-ink);
  }
</style>
