<script lang="ts">
  // The audit log: what people, agents and the operator did in the cell,
  // newest first, over a period. Export gives the whole period as CSV,
  // with the filter that is picked.
  import { onMount } from "svelte";
  import { api, must } from "../lib/api/client";
  import type { components } from "../lib/api/schema";
  import { auditCsv, fits, type Filter } from "../lib/audit";
  import { download } from "../lib/csv";
  import { newest, STALE } from "../lib/newest";
  import { itemPath } from "../lib/route";
  import Button from "../lib/ui/Button.svelte";
  import Icon from "../lib/ui/Icon.svelte";
  import Segmented from "../lib/ui/Segmented.svelte";
  import Tag from "../lib/ui/Tag.svelte";

  type Action = components["schemas"]["Action"];
  type Days = "7" | "30" | "90";

  let days = $state<Days>("7");
  let filter = $state<Filter>("all");
  let rows = $state<Action[] | null>(null);
  let next = $state<string | undefined>();
  let failed = $state("");
  let more = $state(false);
  let exporting = $state(false);

  const periods = [
    ["7", "7 days"],
    ["30", "30 days"],
    ["90", "90 days"],
  ] as const;
  const filters = [
    ["all", "All"],
    ["person", "People"],
    ["agent", "Agents"],
    ["operator", "Operator"],
    ["machine", "Machines"],
    ["failed", "Not done"],
    ["security", "Security"],
  ] as const;

  const message = (e: unknown) => (e instanceof Error ? e.message : String(e));
  const since = (d: Days) => new Date(Date.now() - Number(d) * 86400_000).toISOString();
  const page = (from: string, limit: number, before?: string) => api.GET("/v0/actions", { params: { query: { since: from, limit, before } } });

  // One guard for the first page and the ones after it: a new period
  // drops a page of the old one that is still on its way.
  const guard = newest();
  let from = "";
  async function load() {
    from = since(days);
    rows = null;
    next = undefined;
    try {
      const answer = await guard(page(from, 200));
      if (answer === STALE) return;
      const p = must(answer);
      rows = p.actions;
      next = p.next;
      failed = "";
    } catch (e) {
      failed = message(e);
    }
  }
  async function loadMore() {
    if (!rows || !next) return;
    more = true;
    try {
      const answer = await guard(page(from, 200, next));
      if (answer === STALE) return;
      const p = must(answer);
      rows = [...rows, ...p.actions];
      next = p.next;
      failed = "";
    } catch (e) {
      failed = message(e);
    } finally {
      more = false;
    }
  }
  onMount(() => {
    void load();
  });

  let shown = $derived((rows ?? []).filter((a) => fits(a, filter)));

  // createUser reads "Create user"; what the operator ran (update) and an
  // unnamed call (POST /v0/...) stay as they are.
  const said = (action: string) => (/^[a-z][A-Za-z]*$/.test(action) ? action.replace(/[A-Z]/g, (x) => ` ${x.toLowerCase()}`).replace(/^./, (x) => x.toUpperCase()) : action);
  const who = (a: Action) => (a.actorKind === "operator" ? "Operator" : a.actor);
  const ends = {
    succeeded: ["ok", "Done"],
    accepted: ["neutral", "Accepted"],
    failed: ["warn", "Failed"],
    rolledBack: ["warn", "Rolled back"],
  } as const;
  const outcome = (a: Action) => (a.outcome ? ends[a.outcome] : (["neutral", "No end recorded"] as const));
  const clock = (iso: string) => {
    const d = new Date(iso);
    const time = d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
    return d.toDateString() === new Date().toDateString() ? time : `${d.toLocaleDateString([], { day: "numeric", month: "short" })} ${time}`;
  };
  const full = (iso: string) => new Date(iso).toLocaleString([], { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", second: "2-digit" });

  async function exportCsv() {
    exporting = true;
    try {
      const { name, body } = await auditCsv(async (s, before) => must(await page(s, 1000, before)), from, filter);
      download(name, body);
      failed = "";
    } catch (e) {
      failed = message(e);
    } finally {
      exporting = false;
    }
  }
</script>

<header class="page-head">
  <div>
    <h1>Audit log</h1>
    <p>Who changed what in the cell: people, agents, the operator and machines joining or leaving, newest first. Refused changes are in it as not done; reads are not.</p>
  </div>
</header>

{#if failed}<p class="fail" role="alert">{failed}</p>{/if}

<section class="sec" aria-labelledby="h-log">
  <div class="sec-head">
    <h2 id="h-log">Actions</h2>
    <span>{rows ? `${shown.length} shown${next ? ", older ones below" : ""}` : ""}</span>
  </div>
  <div class="bar">
    <Segmented value={days} options={periods} label="Period" onpick={(d) => { days = d; load(); }} />
    <Segmented bind:value={filter} options={filters} label="Which actions" />
    <span class="end">
      <Button kind="outline" size="sm" onclick={exportCsv} disabled={!rows?.length || exporting}><Icon name="download" size={14} stroke={2} />{exporting ? "Exporting" : "Export"}</Button>
    </span>
  </div>
  {#if rows === null}
    {#if !failed}<p class="empty plain">Reading the audit log</p>{/if}
  {:else if shown.length}
    <ul class="log">
      {#each shown as a (a.id)}
        {@const [tone, end] = outcome(a)}
        <li>
          <time class="mono" datetime={a.startedAt} title={full(a.startedAt)}>{clock(a.startedAt)}</time>
          <span class="by {a.actorKind}" title={a.actor}><span aria-hidden="true"></span>{who(a)}</span>
          <span class="what" title={a.security ?? a.detail}><strong>{said(a.action)}</strong>{#if a.detail}<span>{a.detail}</span>{/if}</span>
          {#if a.security}<Tag tone="warn">Security</Tag>{/if}
          <span class="on mono" title={a.targets.join(", ")}>{a.targets.join(", ")}</span>
          <Tag {tone}>{end}</Tag>
          {#if a.task}
            <a class="task" href={itemPath("/agents", a.task)} aria-label="The task {a.task}" title="The task {a.task}"><Icon name="spark" size={14} stroke={2} /></a>
          {:else}
            <span class="task" aria-hidden="true"></span>
          {/if}
        </li>
      {/each}
    </ul>
  {:else}
    <p class="empty plain">Nothing {filter === "all" ? "" : "of this kind "}in the last {days} days{next ? " so far" : ""}.</p>
  {/if}
  {#if rows && next}
    <div class="more"><Button kind="outline" size="sm" onclick={loadMore} disabled={more}>{more ? "Reading" : "Show older"}</Button></div>
  {/if}
</section>

<style>
  .bar {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 12px;
    margin-bottom: 8px;
  }
  .bar .end {
    margin-left: auto;
  }
  .log {
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .log li {
    display: flex;
    align-items: center;
    gap: 12px;
    min-height: 46px;
    border-bottom: 1px solid var(--color-line);
    font-size: 13px;
    color: var(--color-ink);
  }
  time {
    flex: none;
    width: 96px;
    font-size: 12px;
    color: var(--color-muted);
  }
  .by {
    flex: none;
    display: inline-flex;
    align-items: center;
    gap: 7px;
    width: 160px;
    font-size: 12px;
    color: var(--color-muted);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .by span {
    flex: none;
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--color-operator);
  }
  .by.agent span {
    background: var(--color-agent);
  }
  .by.person span {
    background: var(--color-ink);
  }
  .by.machine span {
    background: var(--color-muted);
  }
  .what {
    flex: 1;
    min-width: 0;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .what strong {
    font-weight: 500;
  }
  .what span {
    margin-left: 8px;
    color: var(--color-muted);
  }
  .on {
    flex: none;
    width: 200px;
    font-size: 12px;
    color: var(--color-text);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .task {
    flex: none;
    display: inline-flex;
    width: 16px;
    color: var(--color-agent);
  }
  .more {
    margin-top: 14px;
  }
  .empty.plain {
    padding: 0;
  }
  @media (max-width: 860px) {
    .on {
      display: none;
    }
    .by {
      width: 110px;
    }
  }
  /* Phones: the action gets its own line; time, actor and state sit below it. */
  @media (max-width: 720px) {
    .log li {
      display: grid;
      grid-template-columns: auto minmax(0, 1fr) auto auto;
      grid-template-areas:
        "what what what task"
        "time by tag .";
      align-items: center;
      gap: 4px 12px;
      padding: 10px 0;
    }
    .what {
      grid-area: what;
      white-space: normal;
      overflow: visible;
      text-overflow: clip;
      overflow-wrap: anywhere;
    }
    .what span {
      display: block;
      margin-left: 0;
    }
    time {
      grid-area: time;
      width: auto;
    }
    .by {
      grid-area: by;
      width: auto;
      min-width: 0;
    }
    .log li > :global(.tag) {
      grid-area: tag;
    }
    .task {
      grid-area: task;
      width: 32px;
      height: 32px;
      align-items: center;
      justify-content: center;
    }
  }
</style>
