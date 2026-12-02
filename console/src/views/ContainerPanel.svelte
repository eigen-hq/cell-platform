<script lang="ts">
  // One container up close, over the app page: its state, what it uses,
  // its live log (or the run before the restart) and what the cluster said
  // about its pod.
  import type { components } from "../lib/api/schema";
  import { imageOf, logoKeysOf, mb, processor, status, tight, type Container, type Pod } from "../lib/container";
  import { plural } from "../lib/text";
  import { ago } from "../lib/time";
  import Drawer from "../lib/ui/Drawer.svelte";
  import EventList from "../lib/ui/EventList.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import Logo from "../lib/ui/Logo.svelte";
  import Meter from "../lib/ui/Meter.svelte";
  import Segmented from "../lib/ui/Segmented.svelte";
  import Tag from "../lib/ui/Tag.svelte";
  import ContainerLog from "./ContainerLog.svelte";

  type AppEvent = components["schemas"]["AppEvent"];
  let {
    app,
    pod,
    container: c,
    events,
    gone = false,
    onclose,
  }: { app: string; pod: Pod; container: Container; events: AppEvent[]; gone?: boolean; onclose: () => void } = $props();

  // This run, live; a container that restarted also has the run before.
  let run = $state<"now" | "before">("now");
  const s = $derived(status(c));
  const mine = $derived(events.filter((e) => e.object === `Pod/${pod.name}`));
</script>

<Drawer wide title={c.name} subtitle="{imageOf(c)} in {pod.name}" {onclose}>
  {#snippet lead()}<Logo keys={logoKeysOf(c)} icon="box" size={48} />{/snippet}
  <div class="facts">
    <div class="fact">
      <span class="k">State</span>
      <span class="v"><Tag tone={s.tone}><Icon name={s.icon} size={12} stroke={2.4} />{s.word}</Tag></span>
    </div>
    <div class="fact">
      <span class="k">Restarts</span>
      <span class="v" class:bad={c.restarts && s.tone === "warn"}><Icon name="restart" size={14} />{c.restarts}</span>
    </div>
    <div class="fact">
      <span class="k">Started</span>
      <span class="v"><Icon name="clock" size={14} />{ago(pod.createdAt)}</span>
    </div>
    <div class="fact">
      <Meter icon="mem" label="Memory" used={c.memoryUsed} limit={c.memoryLimit} format={mb} hot={tight(c)} />
    </div>
    <div class="fact">
      <Meter icon="cpu" label="Processor" used={c.cpuUsed} limit={c.cpuLimit} format={processor} />
    </div>
  </div>

  {#if gone}<p class="note warn" role="status">This pod has ended. The page shows the pods that run now.</p>{/if}
  {#if c.message}<p class="note">{c.message}</p>{/if}
  {#if c.lastExit}
    <p class="note" class:warn={s.tone === "warn"}>
      Last exit {ago(c.lastExit.at)}: <strong>{c.lastExit.reason}</strong>, code {c.lastExit.exitCode}{c.lastExit.message ? `. ${c.lastExit.message}` : ""}
      {#if tight(c)}It is close to its memory limit.{/if}
    </p>
  {/if}

  <section class="part" aria-labelledby="h-log">
    <div class="head">
      <h3 id="h-log">Log</h3>
      {#if c.restarts}
        <Segmented label="Which run" bind:value={run} options={[["now", "This run"], ["before", "Before the restart"]]} />
      {/if}
    </div>
    {#if !gone}
      <ContainerLog {app} pod={pod.name} container={c.name} previous={run === "before"} restarts={c.restarts} />
    {:else}
      <p class="quiet">The log ended with the pod.</p>
    {/if}
  </section>

  <section class="part" aria-labelledby="h-pod-events">
    <div class="head">
      <h3 id="h-pod-events">Events of the pod</h3>
      <span class="quiet">{mine.length ? plural(mine.length, "event") : ""}</span>
    </div>
    {#if mine.length}
      <EventList events={mine} label="Events of {pod.name}" />
    {:else}
      <p class="quiet">Nothing happened to this pod lately.</p>
    {/if}
  </section>
</Drawer>

<style>
  .facts {
    display: grid;
    grid-template-columns: repeat(3, auto) repeat(2, minmax(120px, 1fr));
    gap: 16px 28px;
    padding: 16px 20px;
    border-radius: var(--radius-box);
    background: var(--color-surface-2);
    box-shadow: inset 0 0 0 1px var(--color-line);
  }
  .fact {
    display: grid;
    gap: 6px;
    align-content: start;
    min-width: 0;
  }
  .k {
    font-size: 12px;
    color: var(--color-muted);
  }
  .v {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-size: 15px;
    font-weight: 500;
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
  }
  .v > :global(svg) {
    color: var(--color-muted);
  }
  .v.bad,
  .v.bad > :global(svg) {
    color: var(--color-warn-ink);
  }
  .note {
    margin: 0;
    padding: 10px 14px;
    border-radius: var(--radius-control);
    background: var(--color-surface-2);
    box-shadow: inset 0 0 0 1px var(--color-line);
    font-size: 13px;
    color: var(--color-text);
  }
  .note.warn {
    background: var(--color-warn-bg);
    box-shadow: inset 0 0 0 1px var(--color-warn-edge);
    color: var(--color-warn-text);
  }
  .note strong {
    font-weight: 500;
    color: var(--color-ink);
  }
  .part {
    display: grid;
    gap: 12px;
  }
  .head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    min-height: 34px;
  }
  h3 {
    margin: 0;
    font-size: 16px;
    font-weight: 500;
  }
  .quiet {
    margin: 0;
    font-size: 13px;
    color: var(--color-muted);
  }
  @media (max-width: 720px) {
    .facts {
      grid-template-columns: repeat(3, minmax(0, 1fr));
    }
    .facts .fact:nth-child(n + 4) {
      grid-column: span 3;
    }
  }
</style>
