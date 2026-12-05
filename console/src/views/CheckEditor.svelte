<script lang="ts">
  // The checks of a change as the decider edits them before approval
  // (E-313): kind, limit in plain units and how long, at most 8. onchange
  // hears the checks as the API takes them and whether all are complete.
  import type { components } from "../lib/api/schema";
  import Icon from "../lib/ui/Icon.svelte";

  type Spec = components["schemas"]["Check"];
  type Kind = Spec["kind"];
  let { checks, onchange }: { checks: Spec[]; onchange: (checks: Spec[], ok: boolean) => void } = $props();

  // Per kind: its label, unit, the API's figure from the shown one and back, a new row's value.
  const kinds: Record<Kind, { label: string; unit: string; to: (v: number) => number; from: (v: number) => number; start: number; top?: number }> = {
    responseTimeBelow: { label: "Response time below", unit: "ms", to: Math.round, from: (v) => v, start: 1000, top: 9999 },
    memoryBelow: { label: "Memory below", unit: "MB", to: (v) => Math.round(v * 1048576), from: (v) => Math.round((v / 1048576) * 10) / 10, start: 512 },
    cpuBelow: { label: "Processor below", unit: "cores", to: (v) => Math.round(v * 1000), from: (v) => v / 1000, start: 0.5 },
    noRestarts: { label: "No restarts", unit: "", to: () => 0, from: () => 0, start: 0 },
  };
  const WEEK = 10080;

  type Row = { kind: Kind; value: number | null; minutes: number | null };
  // svelte-ignore state_referenced_locally
  let rows = $state<Row[]>(checks.map((k) => ({ kind: k.kind, value: k.kind === "noRestarts" ? null : kinds[k.kind].from(k.max ?? 0), minutes: k.for / 60 })));

  const fine = (r: Row) => {
    const k = kinds[r.kind];
    const minutes = r.minutes ?? 0;
    if (!Number.isInteger(minutes) || minutes < 1 || minutes > WEEK) return false;
    if (r.kind === "noRestarts") return true;
    const max = k.to(r.value ?? 0);
    return Number.isFinite(max) && max >= 1 && (k.top === undefined || max <= k.top);
  };
  $effect(() => {
    onchange(
      rows.map((r) => (r.kind === "noRestarts" ? { kind: r.kind, for: (r.minutes ?? 0) * 60 } : { kind: r.kind, max: kinds[r.kind].to(r.value ?? 0), for: (r.minutes ?? 0) * 60 })),
      rows.every(fine),
    );
  });
  function kindOf(r: Row, kind: Kind) {
    r.kind = kind;
    r.value = kind === "noRestarts" ? null : kinds[kind].start;
  }
</script>

<div class="edit">
  {#each rows as r, i (i)}
    <div class="row" class:bad={!fine(r)}>
      <Icon name="pulse" size={13} stroke={2} />
      <select aria-label="Check {i + 1}" value={r.kind} onchange={(e) => kindOf(r, e.currentTarget.value as Kind)}>
        {#each Object.entries(kinds) as [k, v] (k)}<option value={k}>{v.label}</option>{/each}
      </select>
      {#if r.kind !== "noRestarts"}
        <label class="num"><input type="number" min="0" step="any" max={kinds[r.kind].top} bind:value={r.value} aria-label="Limit of check {i + 1} in {kinds[r.kind].unit}" /><span>{kinds[r.kind].unit}</span></label>
      {/if}
      <label class="num">for <input type="number" min="1" max={WEEK} step="1" bind:value={r.minutes} aria-label="Minutes of check {i + 1}" /><span>min</span></label>
      <button class="drop" onclick={() => rows.splice(i, 1)} aria-label="Remove check {i + 1}"><Icon name="x" size={13} stroke={2} /></button>
    </div>
  {/each}
  {#if rows.length < 8}
    <button class="add" onclick={() => rows.push({ kind: "noRestarts", value: null, minutes: 15 })}><Icon name="plus" size={13} stroke={2} />Add a check</button>
  {/if}
  {#if rows.some((r) => !fine(r))}
    <p class="hint" role="alert">Each check needs a limit above zero (a response time below 10 s) and 1 minute to 1 week.</p>
  {/if}
</div>

<style>
  .edit {
    display: grid;
    gap: 6px;
    justify-items: start;
  }
  .row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
    font-size: 13px;
    color: var(--color-text);
  }
  select,
  input {
    height: 30px;
    padding: 0 8px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-control);
    background: var(--color-surface);
    color: var(--color-ink);
    font: inherit;
    font-size: 13px;
  }
  input {
    width: 84px;
    font-family: var(--font-mono);
  }
  .bad input:invalid,
  .bad input {
    border-color: var(--color-warn);
  }
  select:focus,
  input:focus {
    outline: 2px solid var(--color-agent);
    outline-offset: -1px;
  }
  .num {
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .num span {
    color: var(--color-muted);
  }
  .drop,
  .add {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    border: 0;
    background: none;
    color: var(--color-muted);
    font: inherit;
    font-size: 13px;
    cursor: pointer;
  }
  .drop {
    width: 26px;
    height: 26px;
    justify-content: center;
    border-radius: 6px;
  }
  .drop:hover,
  .add:hover {
    color: var(--color-ink);
    background: var(--color-hover);
  }
  .add {
    height: 28px;
    padding: 0 8px;
    border-radius: 6px;
  }
  .hint {
    margin: 0;
    font-size: 12.5px;
    color: var(--color-warn-text);
  }
</style>
