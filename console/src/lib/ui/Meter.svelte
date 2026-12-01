<script lang="ts">
  // How much of a limit is in use: a label, the numbers and a bar. Without
  // a limit it shows the use alone; without a use, the limit alone.
  import Icon from "./Icon.svelte";
  import type { IconName } from "./icons";
  let {
    label,
    used,
    limit,
    format,
    hot = false,
    icon,
  }: { label: string; used?: number; limit?: number; format: (v: number) => string; hot?: boolean; icon?: IconName } = $props();
  const pct = $derived(used === undefined || !limit ? null : Math.min(100, Math.max(2, (used / limit) * 100)));
</script>

<span class="meter" class:hot>
  <span class="label">{#if icon}<Icon name={icon} size={14} stroke={1.8} />{/if}{label}</span>
  <span class="nums">
    {#if used !== undefined}<strong>{format(used)}</strong>{:else}<strong class="none">not measured</strong>{/if}
    {#if limit}<span>{used !== undefined ? "of" : "limit"} {format(limit)}</span>{:else}<span>no limit</span>{/if}
  </span>
  <span class="track" aria-hidden="true">{#if pct !== null}<span style:width="{pct}%"></span>{/if}</span>
</span>

<style>
  .meter {
    display: grid;
    grid-template-rows: auto 1fr auto;
    gap: 6px;
    min-width: 0;
  }
  .label {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 12px;
    color: var(--color-muted);
  }
  .nums {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 0 6px;
    font-size: 13px;
    color: var(--color-text);
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }
  strong {
    font-size: 15px;
    font-weight: 500;
    color: var(--color-ink);
  }
  strong.none {
    font-size: 13px;
    font-weight: 400;
    color: var(--color-muted);
  }
  .hot strong {
    color: var(--color-warn-ink);
  }
  .track {
    height: 5px;
    border-radius: 3px;
    background: var(--color-track);
    overflow: hidden;
  }
  .track span {
    display: block;
    height: 100%;
    border-radius: inherit;
    background: var(--color-ok-dot);
    transition: width 0.4s ease;
  }
  .hot .track span {
    background: var(--color-warn);
  }
</style>
