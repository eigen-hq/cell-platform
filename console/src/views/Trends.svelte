<script lang="ts">
  // What shifted in the cell (E-315): each key figure of the apps and
  // machines over the day or week against the one before, as the API's rule
  // found it, worse first. Each shift draws where it was and where it is,
  // and lists the actions on its target in the span (for those who read the
  // action record), each a way into its impact. No cause is claimed.
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { cores, mb } from "../lib/container";
  import { machineName } from "../lib/text";
  import { percent, seconds } from "../lib/usage";
  import Logo from "../lib/ui/Logo.svelte";
  import Segmented from "../lib/ui/Segmented.svelte";
  import Tile from "../lib/ui/Tile.svelte";
  import ChartActions from "./ChartActions.svelte";

  type Answer = components["schemas"]["Trends"];
  type Shift = Answer["shifts"][number];
  type App = components["schemas"]["App"];

  let { admin, apps, title }: { admin: boolean; apps: Map<string, App>; title: (name: string) => string } = $props();

  let range = $state<"24h" | "7d">("7d");
  let got = $state<{ range: string; answer?: Answer; failed?: string } | null>(null);
  $effect(() => {
    const want = range;
    let gone = false;
    api
      .GET("/v0/trends", { params: { query: { range: want } } })
      .then((r) => must(r))
      .then(
        (answer) => !gone && (got = { range: want, answer }),
        (e) => !gone && (got = { range: want, failed: e instanceof Error ? e.message : String(e) }),
      );
    return () => {
      gone = true;
    };
  });

  const figures: Record<Shift["figure"], { label: string; format: (v: number) => string }> = {
    available: { label: "Reached", format: percent },
    responseTime: { label: "Response time", format: seconds },
    errors: { label: "Server errors", format: (v) => `${v === 0 ? "0" : v * 60 < 0.1 ? "<0.1" : (v * 60).toFixed(v * 60 < 10 ? 1 : 0)}/min` },
    memory: { label: "Memory", format: mb },
    cpu: { label: "Processor", format: (v) => `${cores(v)} cores` },
  };
  // The move as people compare it: reach in points, the rest relative.
  function moved(s: Shift): string {
    const d = s.now - s.before;
    if (s.figure === "available") return `${d > 0 ? "+" : "−"}${Math.abs(d * 100).toFixed(1)} pt`;
    if (s.before === 0) return "new";
    return `${d > 0 ? "+" : "−"}${Math.abs((d / s.before) * 100).toFixed(0)}%`;
  }
  // Where before and now sit on one scale: from 0, reach near its top.
  function place(s: Shift): [number, number] {
    const lo = s.figure === "available" ? Math.max(0, Math.min(s.before, s.now) - 0.02) : 0;
    const hi = s.figure === "available" ? 1 : Math.max(s.before, s.now) * 1.15 || 1;
    const x = (v: number) => 4 + ((v - lo) / (hi - lo || 1)) * 112;
    return [x(s.before), x(s.now)];
  }
  const span = $derived(range === "24h" ? "the day before" : "the week before");
  const shifts = $derived(got?.range === range ? got.answer?.shifts : undefined);
</script>

<section class="sec" aria-labelledby="h-trends">
  <div class="sec-head">
    <h2 id="h-trends">What shifted</h2>
    <span>against {span}{shifts ? `, ${shifts.length === 1 ? "1 figure" : `${shifts.length} figures`}` : ""}</span>
    <span class="end"><Segmented label="Span" options={[["24h", "Day"], ["7d", "Week"]] as const} bind:value={range} /></span>
  </div>
  {#if got?.failed && got.range === range}
    <p class="empty plain">No trends: {got.failed}</p>
  {:else if !shifts}
    <p class="empty plain">Comparing the figures</p>
  {:else if !shifts.length}
    <p class="empty plain">Nothing shifted against {span}: reach, response time, errors, memory and processor stayed within their bounds.</p>
  {:else}
    <ul class="list shifts">
      {#each shifts as s (s.target + s.figure)}
        {@const [kind, name] = s.target.split("/") as [string, string]}
        {@const [b, n] = place(s)}
        <li>
          <div class="row">
            {#if kind === "app"}
              <Logo app={apps.get(name) ?? { name }} title={title(name)} size={28} />
            {:else}
              <Tile icon="server" size={28} />
            {/if}
            <span class="who">
              <strong>{kind === "app" ? title(name) : machineName(name)}</strong>
              <small>{figures[s.figure].label}</small>
            </span>
            <svg class="pair" viewBox="0 0 120 16" width="120" height="16" role="img" aria-label="{figures[s.figure].label} from {figures[s.figure].format(s.before)} to {figures[s.figure].format(s.now)}">
              <line x1="4" x2="116" y1="8" y2="8" class="track" />
              <line x1={b} x2={n} y1="8" y2="8" class="span {s.worse ? 'worse' : 'better'}" />
              <circle cx={b} cy="8" r="3.5" class="before" />
              <circle cx={n} cy="8" r="4.5" class="now {s.worse ? 'worse' : 'better'}" />
            </svg>
            <span class="mono vals">{figures[s.figure].format(s.before)} <span class="quiet">→</span> {figures[s.figure].format(s.now)}</span>
            <span class="mono delta {s.worse ? 'worse' : 'better'}">{moved(s)}</span>
          </div>
          {#if s.actions?.length}
            <div class="acts"><ChartActions actions={s.actions} target={s.target} opens={admin} /></div>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
</section>

<style>
  .shifts li + li {
    border-top: 1px solid var(--color-hairline);
  }
  .row {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto minmax(140px, auto) 64px;
    align-items: center;
    gap: 14px;
    padding: 12px 18px;
  }
  .who {
    min-width: 0;
  }
  .who strong,
  .who small {
    display: block;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .who strong {
    font-weight: 500;
  }
  .who small {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .track {
    stroke: var(--color-line);
    stroke-width: 2;
    stroke-linecap: round;
  }
  .span {
    stroke-width: 2;
  }
  .before {
    fill: var(--color-surface);
    stroke: var(--color-muted);
    stroke-width: 1.5;
  }
  .worse {
    color: var(--color-warn-text);
    stroke: var(--color-warn);
    fill: var(--color-warn);
  }
  .better {
    color: var(--color-text);
    stroke: var(--color-ok);
    fill: var(--color-ok);
  }
  .vals {
    font-size: 12.5px;
    color: var(--color-ink);
    text-align: right;
  }
  .quiet {
    color: var(--color-muted);
  }
  .delta {
    font-size: 12.5px;
    text-align: right;
    fill: none;
    stroke: none;
  }
  .acts {
    padding: 0 18px 2px 60px;
  }
  @media (max-width: 640px) {
    .row {
      grid-template-columns: auto minmax(0, 1fr) auto;
    }
    .pair {
      display: none;
    }
  }
</style>
