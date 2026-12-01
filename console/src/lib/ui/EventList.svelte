<script lang="ts">
  // What the cluster said about an app or a pod, newest first: warnings
  // stand out, a repeated event shows how often it came.
  import type { components } from "../api/schema";
  import { ago } from "../time";

  type AppEvent = components["schemas"]["AppEvent"];
  let { events, label }: { events: AppEvent[]; label: string } = $props();
</script>

<ol class="events" aria-label={label}>
  {#each events as e, i (i)}
    <li class:warn={e.type === "Warning"}>
      <span class="mark" aria-hidden="true"></span>
      <span class="what">
        <strong>{e.reason}</strong>{#if e.count > 1}<span class="times">{e.count}x</span>{/if}
        <span class="msg">{e.message}</span>
      </span>
      <time datetime={e.last} title={new Date(e.last).toLocaleString()}>{ago(e.last)}</time>
    </li>
  {/each}
</ol>

<style>
  .events {
    margin: 0;
    padding: 4px 0;
    list-style: none;
    border-radius: var(--radius-panel);
    background: var(--color-surface);
    border: 1px solid var(--color-line);
  }
  li {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto;
    align-items: baseline;
    gap: 12px;
    padding: 9px 18px;
    font-size: 13px;
  }
  li + li {
    border-top: 1px solid var(--color-hairline);
  }
  .mark {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--color-line-strong);
    transform: translateY(-1px);
  }
  .warn .mark {
    background: var(--color-warn);
  }
  strong {
    font-weight: 500;
    color: var(--color-ink);
  }
  .warn strong {
    color: var(--color-warn-ink);
  }
  .times {
    margin-left: 6px;
    padding: 0 6px;
    border-radius: var(--radius-chip);
    background: var(--color-tile);
    font-size: 11.5px;
    color: var(--color-text);
    font-variant-numeric: tabular-nums;
  }
  .msg {
    display: block;
    margin-top: 2px;
    color: var(--color-text);
    overflow-wrap: anywhere;
  }
  time {
    font-size: 12px;
    color: var(--color-muted);
    white-space: nowrap;
  }
</style>
