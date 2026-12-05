<script lang="ts">
  // What an action did to a chart's app or machine (E-311): its key figures
  // over 1 hour, 1 day and 1 week before it started and after it ended, as
  // the API computed them, and the other actions in those windows, each of
  // which opens its own impact. No verdict: a figure that moved after an
  // action is not proof the action moved it.
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { said, who } from "../lib/audit";
  import { cores, mb } from "../lib/container";
  import { clock24, day } from "../lib/time";
  import { percent, seconds } from "../lib/usage";
  import Icon from "../lib/ui/Icon.svelte";
  import Tag from "../lib/ui/Tag.svelte";

  type Impact = components["schemas"]["ActionImpact"];
  type Figures = components["schemas"]["ImpactFigures"];

  let { id, target, onpick, onclose }: { id: string; target: string; onpick: (id: string) => void; onclose: () => void } = $props();

  let got = $state<{ id: string; impact?: Impact; failed?: string } | null>(null);
  // Read again every minute while its windows after still fill: an action
  // that runs, or one that ended less than a week ago.
  const filling = (i: Impact) => !i.action.endedAt || i.targets.some((t) => t.windows.some((w) => w.measured < 604800));
  $effect(() => {
    const want = id;
    let gone = false;
    got = null;
    const read = () =>
      api
        .GET("/v0/actions/{id}/impact", { params: { path: { id: want } } })
        .then((r) => must(r))
        .then(
          (impact) => !gone && (got = { id: want, impact }),
          (e) => !gone && (got = { id: want, failed: e instanceof Error ? e.message : String(e) }),
        );
    read();
    const t = setInterval(() => got?.impact && filling(got.impact) && read(), 60000);
    return () => {
      gone = true;
      clearInterval(t);
    };
  });

  const rows: { key: keyof Figures; label: string; format: (v: number) => string }[] = [
    { key: "cpu", label: "Processor", format: (v) => `${cores(v)} cores` },
    { key: "memory", label: "Memory", format: mb },
    { key: "available", label: "Reached", format: percent },
    { key: "responseTime", label: "Response time", format: seconds },
    { key: "errors", label: "Errors", format: (v) => `${v > 0 && v * 60 < 0.05 ? "<0.1" : (v * 60).toFixed(v * 60 < 10 ? 1 : 0)}/min` },
  ];
  const spanName = { "1h": "1 hour", "1d": "1 day", "1w": "1 week" } as const;
  const action = $derived(got?.impact?.action);
  const mine = $derived(got?.impact?.targets.find((t) => t.target === target));
  const shown = $derived(rows.filter((r) => mine?.windows.some((w) => w.before[r.key] !== undefined || w.after[r.key] !== undefined)));
  const week = $derived(mine?.windows[mine.windows.length - 1]);

  // The change from before to after, as people compare: availability in
  // points, the rest relative.
  function moved(key: keyof Figures, before?: number, after?: number): string {
    if (before === undefined || after === undefined) return "";
    if (key === "available") {
      const d = (after - before) * 100;
      return Math.abs(d) < 0.05 ? "same" : `${d > 0 ? "+" : "−"}${Math.abs(d).toFixed(1)} pt`;
    }
    if (before === 0) return after === 0 ? "same" : "new";
    const p = ((after - before) / before) * 100;
    return Math.abs(p) < 0.5 ? "same" : `${p > 0 ? "+" : "−"}${Math.abs(p).toFixed(0)}%`;
  }
  const lasting = (s: number) => (s >= 86400 ? `${Math.round(s / 86400)} d` : s >= 3600 ? `${Math.round(s / 3600)} h` : `${Math.round(s / 60)} min`);
  // Where another action falls against this one.
  function offset(iso: string): string {
    if (!action) return "";
    const d = (Date.parse(iso) - Date.parse(action.startedAt)) / 1000;
    return `${lasting(Math.abs(d))} ${d < 0 ? "before" : "after"}`;
  }
</script>

<section class="impact" aria-label="Impact of the action">
  <header>
    {#if action}
      <span class="what">
        <strong>{said(action.action)}</strong>
        <span class="by {action.actorKind}"><span aria-hidden="true"></span>{who(action)}</span>
        <span class="mono quiet">{day(action.startedAt)} {clock24(action.startedAt)}</span>
        {#if action.outcome === "failed" || action.outcome === "rolledBack"}<Tag tone="warn">{action.outcome === "failed" ? "failed" : "rolled back"}</Tag>{/if}
      </span>
    {:else}
      <span class="what quiet">Reading the impact</span>
    {/if}
    <button class="close" onclick={onclose} aria-label="Close the impact"><Icon name="x" size={14} stroke={2} /></button>
  </header>

  {#if got?.failed}
    <p class="quiet">No impact: {got.failed}</p>
  {:else if got?.impact && !mine}
    <p class="quiet">This action touched no chart of this page.</p>
  {:else if mine}
    <div class="ledger" role="table" aria-label="Key figures before and after">
      <div class="row head" role="row">
        <span role="columnheader"></span>
        {#each mine.windows as w (w.span)}
          <span role="columnheader">
            {spanName[w.span]}{#if !action?.endedAt}<small>runs</small>{:else if w.measured < { "1h": 3600, "1d": 86400, "1w": 604800 }[w.span]}<small>{lasting(w.measured)} so far</small>{/if}
          </span>
        {/each}
      </div>
      {#each shown as r (r.key)}
        <div class="row" role="row">
          <span class="fig" role="rowheader">{r.label}</span>
          {#each mine.windows as w (w.span)}
            {@const b = w.before[r.key]}
            {@const a = w.after[r.key]}
            <span class="cell" role="cell">
              <span class="mono">{b === undefined ? "–" : r.format(b)} <span class="arrow" aria-label="then">→</span> {a === undefined ? "not yet" : r.format(a)}</span>
              {#if moved(r.key, b, a)}<small class="mono">{moved(r.key, b, a)}</small>{/if}
            </span>
          {/each}
        </div>
      {/each}
    </div>
    {#if week?.others.length}
      <p class="around">Around it, in the week before and after:</p>
      <ul class="others">
        {#each week.others as o (o.id)}
          <li>
            <button onclick={() => onpick(o.id)}>
              <strong>{said(o.action)}</strong>
              <span class="by {o.actorKind}"><span aria-hidden="true"></span>{who(o)}</span>
              <span class="mono quiet">{offset(o.startedAt)}</span>
            </button>
          </li>
        {/each}
      </ul>
    {:else}
      <p class="around quiet">Nothing else happened to it in the week before and after.</p>
    {/if}
  {:else}
    <div class="wait" aria-label="Reading"><span></span><span></span><span></span></div>
  {/if}
</section>

<style>
  .impact {
    display: grid;
    gap: 12px;
    padding: 16px 18px;
    border-radius: var(--radius-panel);
    background: var(--color-surface);
    border: 1px solid var(--color-line);
  }
  header {
    display: flex;
    align-items: center;
    gap: 10px;
  }
  .what {
    flex: 1;
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px 12px;
    min-width: 0;
    font-size: 13px;
  }
  .what strong {
    font-weight: 600;
    color: var(--color-ink);
  }
  .quiet {
    color: var(--color-muted);
    font-size: 12.5px;
    margin: 0;
  }
  .by {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    color: var(--color-text);
    font-size: 12.5px;
  }
  .by > span {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--color-ink);
  }
  .by.agent > span {
    background: var(--color-agent);
  }
  .close {
    display: grid;
    place-items: center;
    width: 26px;
    height: 26px;
    border: 0;
    border-radius: 6px;
    background: none;
    color: var(--color-muted);
    cursor: pointer;
  }
  .close:hover {
    background: var(--color-hover);
    color: var(--color-ink);
  }
  .ledger {
    display: grid;
    border-top: 1px solid var(--color-hairline);
  }
  .row {
    display: grid;
    grid-template-columns: minmax(96px, 0.7fr) repeat(3, minmax(0, 1fr));
    gap: 12px;
    padding: 8px 0;
    border-bottom: 1px solid var(--color-hairline);
    align-items: baseline;
  }
  .row.head {
    font-size: 11.5px;
    color: var(--color-muted);
    padding: 6px 0;
  }
  .row.head small {
    margin-left: 6px;
  }
  .fig {
    font-size: 12.5px;
    color: var(--color-text);
  }
  .cell {
    display: grid;
    gap: 2px;
    min-width: 0;
  }
  .cell .mono {
    font-size: 12px;
    color: var(--color-ink);
  }
  .cell small {
    font-size: 11px;
    color: var(--color-muted);
  }
  .arrow {
    color: var(--color-muted);
  }
  .around {
    margin: 0;
    font-size: 12.5px;
    color: var(--color-text);
  }
  .others {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .others button {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    height: 28px;
    padding: 0 10px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-chip);
    background: var(--color-surface-2);
    color: var(--color-text);
    font: inherit;
    font-size: 12px;
    cursor: pointer;
  }
  .others button:hover {
    border-color: var(--color-line-strong);
  }
  .others strong {
    font-weight: 500;
    color: var(--color-ink);
  }
  .wait {
    display: flex;
    gap: 5px;
    padding: 8px 0;
  }
  .wait span {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--color-line-strong);
  }
  @media (max-width: 640px) {
    .row {
      grid-template-columns: 1fr 1fr;
    }
    .row.head span:first-child,
    .fig {
      grid-column: 1 / -1;
    }
  }
</style>
