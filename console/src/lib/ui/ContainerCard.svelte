<script lang="ts">
  // One container at a glance: its project's logo, its state, what it uses
  // of its limits and how it last ended. With onopen it is a button that
  // opens the details. Knows nothing about the API, so an agent's answer
  // can show it too.
  import { imageOf, logoKeysOf, mb, processor, status, tight, type Container, type Pod } from "../container";
  import { plural } from "../text";
  import { ago } from "../time";
  import Icon from "./Icon.svelte";
  import Logo from "./Logo.svelte";
  import Meter from "./Meter.svelte";
  import Tag from "./Tag.svelte";

  let { pod, container: c, onopen }: { pod: Pod; container: Container; onopen?: () => void } = $props();
  const s = $derived(status(c));
</script>

{#snippet body()}
  <span class="top">
    <Logo keys={logoKeysOf(c)} icon="box" size={40} />
    <span class="id">
      <strong class="name">{c.name}</strong>
      <span class="image" title="{c.image} in {pod.name}">{imageOf(c)}</span>
    </span>
    <Tag tone={s.tone}><Icon name={s.icon} size={12} stroke={2.4} />{s.word}</Tag>
    {#if onopen}<span class="chev" aria-hidden="true"><Icon name="right" size={14} stroke={2} /></span>{/if}
  </span>
  <span class="meters">
    <Meter icon="mem" label="Memory" used={c.memoryUsed} limit={c.memoryLimit} format={mb} hot={tight(c)} />
    <Meter icon="cpu" label="Processor" used={c.cpuUsed} limit={c.cpuLimit} format={processor} />
  </span>
  <span class="foot">
    <span class="fact"><Icon name="clock" size={13} />started {ago(pod.createdAt)}</span>
    {#if c.restarts}<span class="fact" class:bad={s.tone === "warn"}><Icon name="restart" size={13} />{plural(c.restarts, "restart")}</span>{/if}
  </span>
  {#if c.lastExit}
    <span class="exit" class:bad={s.tone === "warn"}>Last exit {ago(c.lastExit.at)}: <strong>{c.lastExit.reason}</strong>, code {c.lastExit.exitCode}</span>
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
    gap: 16px;
    align-content: start;
    width: 100%;
    padding: 16px 18px;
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
    transition: box-shadow 0.16s ease;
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
    gap: 12px;
    min-width: 0;
  }
  .id {
    flex: 1;
    display: grid;
    gap: 2px;
    min-width: 0;
  }
  .name,
  .image {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .name {
    font-size: 15px;
    font-weight: 500;
    color: var(--color-ink);
  }
  .image {
    font-family: var(--font-mono);
    font-size: 11.5px;
    color: var(--color-muted);
  }
  .chev {
    display: flex;
    color: var(--color-muted);
    transition: transform 0.16s ease, color 0.16s ease;
  }
  .meters {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 16px;
  }
  .foot {
    display: flex;
    flex-wrap: wrap;
    gap: 6px 16px;
    padding-top: 12px;
    border-top: 1px solid var(--color-hairline);
  }
  .fact {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 12.5px;
    color: var(--color-muted);
    white-space: nowrap;
  }
  .fact.bad {
    color: var(--color-warn-ink);
  }
  .exit {
    margin-top: -8px;
    font-size: 12.5px;
    color: var(--color-text);
  }
  .exit strong {
    font-weight: 500;
  }
  .exit.bad {
    color: var(--color-warn-ink);
  }
</style>
