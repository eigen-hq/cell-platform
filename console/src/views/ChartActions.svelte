<script lang="ts">
  // The actions marked on a page's charts (E-311), newest first, each a way
  // into what it did to the figures for admins (opens), the record alone
  // for auditors. Picking happens here, not on the chart, whose pointer and
  // keys read the figures.
  import type { components } from "../lib/api/schema";
  import { failed, said, who } from "../lib/audit";
  import { clock24, day } from "../lib/time";
  import ActionImpact from "./ActionImpact.svelte";

  type Action = components["schemas"]["Action"];
  let { actions, target, opens = true }: { actions: Action[]; target: string; opens?: boolean } = $props();

  const LIMIT = 6;
  let all = $state(false);
  let open = $state<string | null>(null);
  const newest = $derived([...actions].reverse());
  const shown = $derived(all ? newest : newest.slice(0, LIMIT));
</script>

{#if actions.length}
  <div class="actions">
    <ul aria-label="Actions in this span">
      {#each shown as a (a.id)}
        <li>
          {#snippet line()}
            <span class="flag {failed(a) ? 'warn' : a.actorKind === 'agent' ? 'agent' : 'plain'}" aria-hidden="true"></span>
            <strong>{said(a.action)}</strong>
            <span>{who(a)}</span>
            <span class="mono">{day(a.startedAt)} {clock24(a.startedAt)}</span>
          {/snippet}
          {#if opens}
            <button class="chip" class:on={open === a.id} aria-pressed={open === a.id} onclick={() => (open = open === a.id ? null : a.id)}>{@render line()}</button>
          {:else}
            <span class="chip">{@render line()}</span>
          {/if}
        </li>
      {/each}
      {#if newest.length > LIMIT}
        <li><button class="chip more" onclick={() => (all = !all)}>{all ? "Fewer" : `All ${newest.length}`}</button></li>
      {/if}
    </ul>
    {#if open}
      <ActionImpact id={open} {target} onpick={(id) => (open = id)} onclose={() => (open = null)} />
    {/if}
  </div>
{/if}

<style>
  .actions {
    display: grid;
    gap: 10px;
    margin-bottom: 14px;
  }
  ul {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .chip {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    height: 28px;
    padding: 0 10px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-chip);
    background: var(--color-surface);
    color: var(--color-text);
    font: inherit;
    font-size: 12px;
    cursor: pointer;
  }
  button.chip:hover {
    border-color: var(--color-line-strong);
  }
  span.chip {
    cursor: default;
  }
  .chip.on {
    border-color: var(--color-ink);
  }
  strong {
    font-weight: 500;
    color: var(--color-ink);
  }
  .mono {
    color: var(--color-muted);
  }
  .more {
    color: var(--color-muted);
  }
  .flag {
    width: 7px;
    height: 7px;
    border-radius: 1.5px;
    transform: rotate(45deg);
    background: var(--color-ink);
  }
  .flag.agent {
    background: var(--color-agent);
  }
  .flag.warn {
    background: var(--color-warn);
  }
</style>
